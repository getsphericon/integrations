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

var readImportPage = operation[ImportStreamReader, *v1.ReadImportPageRequest, *v1.ReadImportPageResponse]{
	name: "ReadImportPage", timeout: importReadTimeout,
	of:     func(p Provider) ImportStreamReader { return p.ImportStreams },
	method: ImportStreamReader.ReadImportPage, rpc: v1.ExecutorV6ServiceClient.ReadImportPage,
	declared: func(manifest *v1.ProviderManifest) bool { return len(manifest.GetDataSource().GetImportStreams()) != 0 },
	accepts: func(manifest *v1.ProviderManifest, req *v1.ReadImportPageRequest) bool {
		return slices.ContainsFunc(manifest.GetDataSource().GetImportStreams(), func(stream *v1.ImportStream) bool {
			return stream.GetId() == req.GetStreamId() && slices.Contains(stream.GetSyncModes(), req.GetSyncMode()) &&
				(stream.GetReadsChanges() || !asksForChanges(req.GetWindow()))
		})
	},
	refuse: withIssue(func(issue *v1.Issue) *v1.ReadImportPageResponse { return &v1.ReadImportPageResponse{Issue: issue} }),
	check: invalidUnless(func(req *v1.ReadImportPageRequest) bool {
		return req.GetAccountId() != "" && req.GetStreamId() != "" && req.GetSyncMode() != "" && len(req.GetCheckpoint()) <= 8192
	}),
	sound: validImportResult,
}

func (r *Registry) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	return readImportPage.run(ctx, r, req)
}

func (r *remote) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	return readImportPage.call(ctx, r, req)
}

func (s *server) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	return readImportPage.serve(ctx, s.executor, req)
}

func validImportResult(result *v1.ReadImportPageResponse) bool {
	if proto.Size(result) > 2<<20 || len(result.GetCheckpoint()) > 8192 || len(result.GetOperations()) > 500 {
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
