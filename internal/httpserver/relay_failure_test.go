package httpserver

import (
	"testing"

	"cliproxy-portal/internal/cpamp"
	"cliproxy-portal/internal/service"
)

func TestIncompleteRelayDisplaysActualHTTPStatus(t *testing.T) {
	code := func(n int64) *int64 { return &n }
	for _, tc := range []struct {
		in       cpamp.EventRow
		expected string
	}{
		{cpamp.EventRow{Source: "cpr", Failed: true, FailStatusCode: code(200), FailSummary: service.GatewayFailureMessage("cpr_cancelled")}, "HTTP 200 · CPR request canceled"},
		{cpamp.EventRow{Failed: true, FailStatusCode: code(200)}, "HTTP 200 · Connection interrupted or response incomplete"},
		{cpamp.EventRow{Failed: true, FailStatusCode: code(200), UpstreamHTTPStatus: 429, FailSummary: "Upstream request failed"}, "HTTP 200 · Upstream HTTP 429 · Upstream request failed"},
		{cpamp.EventRow{Failed: true, FailStatusCode: code(503), UpstreamHTTPStatus: 503}, "HTTP 503"},
		{cpamp.EventRow{Failed: true, UpstreamHTTPStatus: 502}, "Upstream HTTP 502"},
		{cpamp.EventRow{Failed: true, FailSummary: "Connection interrupted"}, "HTTP status not recorded · Connection interrupted"},
		{cpamp.EventRow{Failed: true, FailStatusCode: code(0)}, "HTTP status not recorded"},
		{cpamp.EventRow{FailStatusCode: code(200)}, ""},
	} {
		if got := requestFailureText(tc.in); got != tc.expected {
			t.Errorf("%q want %q", got, tc.expected)
		}
	}
}
