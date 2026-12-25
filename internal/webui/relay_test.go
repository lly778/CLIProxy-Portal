package webui

import (
	"strings"
	"testing"
)

func TestRelayPanel(t *testing.T) {
	renderer, e := NewRenderer()
	if e != nil {
		t.Fatal(e)
	}
	for _, on := range []bool{false, true} {
		var b strings.Builder
		v := AdminUpstreamsView{LayoutView: LayoutView{ActiveNav: "admin-upstreams", CSRFToken: "csrf-test"}, Channel: "codex", HideChannel: true, Relay: &RelayPanel{Active: on, Profiles: map[string]string{"openai": "{}"}, Revision: 5, Accounts: []RelayAccount{{ID: "a", Label: "example"}}}}
		if e = renderer.Execute(&b, PageAdminUpstreams, v); e != nil {
			t.Fatal(e)
		}
		if !strings.Contains(b.String(), "配置模型与预设") || strings.Contains(b.String(), "保存模型映射") {
			t.Fatal("missing original editor")
		}
		if strings.Contains(b.String(), `value="cpr">切换到 CPR</button>`) == on || strings.Contains(b.String(), `value="cpa">切回 CPA / CPAMP</button>`) != on || !strings.Contains(b.String(), `action="/admin/relay"`) {
			t.Fatalf("unexpected switch control, active=%v", on)
		}
	}
}
