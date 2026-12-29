package awssms_test

import (
	"io"
	"net/http"
	"testing"

	"github.com/getsphericon/integrations/integrationstest"
)

// The AWS SDK labels its error count with the code as the endpoint returned it, so none of its
// metrics are recorded.
func TestRefusedSendRecordsNoMetricOfTheSDK(t *testing.T) {
	check := integrationstest.RecordMetrics(t)
	for mode, executor := range executors(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"__type":"person@example.com"}`)
	}) {
		if _, err := executor.SendSMS(t.Context(), sendRequest()); err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
	}
	check("operation=SendSMS,result=refused", 2, "person", "example.com")
}
