package httpserver

import (
	"testing"
	"time"

	"cliproxy-portal/internal/cpamp"
	"cliproxy-portal/internal/service"
)

func TestNativeRelayUsesSharedRequestLabels(t *testing.T) {
	s := &Server{}
	s.Cfg.TimeZone = time.UTC
	ok, bad := int64(200), int64(502)
	for _, tc := range []struct {
		event                 cpamp.EventRow
		status, label, detail string
	}{
		{cpamp.EventRow{UpstreamOutcome: "succeeded"}, "success", "成功", ""},
		{cpamp.EventRow{UpstreamOutcome: "failed", Failed: true, FailStatusCode: &bad}, "failed", "失败", "HTTP 502"},
		{cpamp.EventRow{UpstreamOutcome: "cancelled", FailStatusCode: &ok, FailSummary: service.GatewayFailureMessage("cpr_cancelled")}, "failed", "失败", "HTTP 200 · CPR request canceled"},
	} {
		tc.event.PortalNative = true
		got := s.requestView(tc.event)
		if got.Status != tc.status || got.StatusLabel != tc.label || got.Error != tc.detail {
			t.Errorf("%s: got %q %q %q", tc.event.UpstreamOutcome, got.Status, got.StatusLabel, got.Error)
		}
	}
}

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
