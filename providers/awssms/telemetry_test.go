package awssms_test

import (
	"net/http"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/stretchr/testify/assert"
)

// The AWS SDK labels its error count with the code as the endpoint returned it, so none of its
// metrics are recorded.
func TestRefusedSendRecordsNoMetricOfTheSDK(t *testing.T) {
	check := integrationstest.RecordMetrics(t)
	each(t, map[string]reply{sendMessage: {http.StatusBadRequest, `{"__type":"person@example.com"}`}},
		func(t *testing.T, executor integrations.Executor, s *api) {
			assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_REFUSED, send(t, executor, sendRequest()).GetResult().GetOutcome())
			assert.Equal(t, []string{sendMessage}, s.calls)
		})
	check("operation=SendSMS,result=refused", 2, "person", "example.com")
}
