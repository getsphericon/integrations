package integrations

import (
	"context"
	"slices"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// ImportStreamReader reads an account-bound page without modifying provider state.
type ImportStreamReader interface {
	ReadImportPage(context.Context, *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error)
}

const importReadTimeout = 30 * time.Second

func (r *Registry) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, importReadTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validImportRequest(req) {
		return unsupportedImport(), nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	reader, ok := entry.provider.(ImportStreamReader)
	if !ok || !ReadsSettings(entry.manifest, req.GetSettingsVersion()) {
		return unsupportedImport(), nil
	}
	if !slices.ContainsFunc(entry.manifest.GetDataSource().GetImportStreams(), func(stream *v1.ImportStream) bool {
		return stream.GetId() == req.GetStreamId() && slices.Contains(stream.GetSyncModes(), req.GetSyncMode()) &&
			(stream.GetReadsChanges() || !asksForChanges(req.GetWindow()))
	}) {
		return unsupportedImport(), nil
	}
	result, err := observeProviderCall(ctx, r, entry, "ReadImportPage", req, reader.ReadImportPage)
	if err != nil {
		return nil, safeOperationError(err)
	}
	if !validImportResult(result) {
		return nil, errExecutorOperation
	}
	return result, nil
}

func (r *remote) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, importReadTimeout)
	defer cancel()
	if !validImportRequest(req) {
		return unsupportedImport(), nil
	}
	result, err := r.client.ReadImportPage(ctx, req)
	if err != nil {
		return nil, safeRPCError(err)
	}
	if !validImportResult(result) {
		return nil, errExecutorOperation
	}
	return result, nil
}

func (s *server) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	reader, ok := s.executor.(ImportStreamReader)
	if !ok {
		return unsupportedImport(), nil
	}
	result, err := reader.ReadImportPage(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return result, nil
}

func validImportRequest(req *v1.ReadImportPageRequest) bool {
	if req.GetProviderId() == "" || req.GetSettingsVersion() == 0 || req.GetAccountId() == "" ||
		req.GetStreamId() == "" || req.GetSyncMode() == "" || len(req.GetCheckpoint()) > 8192 || proto.Size(req) > 32<<10 {
		return false
	}
	_, err := proto.Marshal(req)
	return err == nil
}

func validImportResult(result *v1.ReadImportPageResponse) bool {
	if result == nil || proto.Size(result) > 2<<20 || len(result.GetCheckpoint()) > 8192 || len(result.GetOperations()) > 500 {
		return false
	}
	return !slices.ContainsFunc(result.GetOperations(), func(operation *v1.ImportOperation) bool {
		if skipped := operation.GetSkipped(); skipped != nil {
			return skipped.GetReason() == v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNSPECIFIED
		}
		order := operation.GetEvent().GetOrder()
		return order != nil && !validOrder(order)
	})
}

// asksForChanges says whether a window bounds a read by the time of a change.
func asksForChanges(window *v1.ImportReadWindow) bool {
	return window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != ""
}

func unsupportedImport() *v1.ReadImportPageResponse {
	return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}
}
