package webhookhmac

import (
	"net/http"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// Header is the one value of a header of the callback, its name in any case of its letters. It is empty for a header
// that is absent, and for one sent twice or with several values: which of them the service meant cannot be told.
func Header(req *v1.VerifyCallbackRequest, name string) string {
	var values [][]byte
	for _, header := range req.GetHeaders() {
		if strings.EqualFold(header.GetName(), name) {
			values = append(values, header.GetValues()...)
		}
	}
	if len(values) != 1 {
		return ""
	}
	return string(values[0])
}

// BasicAuth is who the callback says it is from by HTTP basic authentication. The caller compares both.
func BasicAuth(req *v1.VerifyCallbackRequest) (user, password string, ok bool) {
	return (&http.Request{Header: http.Header{"Authorization": {Header(req, "Authorization")}}}).BasicAuth()
}
