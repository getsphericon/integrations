package executor

import (
	"context"
	"slices"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/samber/lo"
	"google.golang.org/protobuf/proto"
)

var readImportPage = operation[integrations.ImportStreamReader, *v1.ReadImportPageRequest, *v1.ReadImportPageResponse]{
	name: "ReadImportPage", timeout: integrations.ReadTimeout,
	to:     knownAccount,
	of:     func(p integrations.Provider) integrations.ImportStreamReader { return p.ImportStreams },
	method: integrations.ImportStreamReader.ReadImportPage, rpc: v1.ExecutorServiceClient.ReadImportPage,
	declared: func(manifest *v1.ProviderManifest) bool { return len(manifest.GetDataSource().GetImportStreams()) != 0 },
	accepts: func(manifest *v1.ProviderManifest, req *v1.ReadImportPageRequest) bool {
		return slices.ContainsFunc(manifest.GetDataSource().GetImportStreams(), func(stream *v1.ImportStream) bool {
			return stream.GetId() == req.GetStreamId() && slices.Contains(stream.GetSyncModes(), req.GetSyncMode()) &&
				(stream.GetReadsChanges() || !asksForChanges(req.GetWindow()))
		})
	},
	refuse: withIssue(func(issue *v1.Issue) *v1.ReadImportPageResponse { return &v1.ReadImportPageResponse{Issue: issue} }),
	check: invalidUnless(func(req *v1.ReadImportPageRequest) bool {
		return req.GetStreamId() != "" && req.GetSyncMode() != "" && len(req.GetCheckpoint()) <= 8192
	}),
	events: importedEvents,
	sound:  validImportResult,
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
		return !validFacts(operation.GetEvent())
	})
}

func importedEvents(result *v1.ReadImportPageResponse) []*v1.EventSourceResult {
	return lo.FilterMap(result.GetOperations(), func(operation *v1.ImportOperation, _ int) (*v1.EventSourceResult, bool) {
		event := operation.GetEvent()
		return event, event != nil
	})
}

// asksForChanges says whether a window bounds a read by the time of a change.
func asksForChanges(window *v1.ImportReadWindow) bool {
	return window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != ""
}
