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
		v := AdminUpstreamsView{
			LayoutView: LayoutView{ActiveNav: "admin-upstreams", CSRFToken: "csrf-test"},
			Channel:    "codex", HideChannel: true, QuotaRefreshLabel: "刷新额度",
			Relay: &RelayPanel{Active: on, Accounts: []RelayAccount{{ID: "a", Label: "example", Enabled: on}}},
		}
		if e = renderer.Execute(&b, PageAdminUpstreams, v); e != nil {
			t.Fatal(e)
		}
		if !strings.Contains(b.String(), "上游账号 1 个") || strings.Contains(b.String(), "客户端 Key") || strings.Contains(b.String(), "补齐 CPR") || strings.Contains(b.String(), "领取和撤销 Key") || strings.Contains(b.String(), "CPR 提供商请求配置") {
			t.Fatalf("unexpected relay footer, active=%v", on)
		}
		if strings.Count(b.String(), "刷新额度") != 1 || strings.Contains(b.String(), `value="refresh"`) {
			t.Fatal("quota refresh should only be available in the page header")
		}
		badge, action := `class="badge danger">已停用</span>`, `value="enable">启用</button>`
		if on {
			badge, action = `class="badge success">已启用</span>`, `value="disable">停用</button>`
		}
		if !strings.Contains(b.String(), badge) || !strings.Contains(b.String(), action) {
			t.Errorf("missing CPR status or toggle, enabled=%v", on)
		}
		for _, attr := range []string{"data-upstream-config-refresh", "data-upstream-quota-refresh ", "data-upstream-quota-region=\"cpr\"", "已启用", "已停用", `value="sync">同步 Key</button>`} {
			if !strings.Contains(b.String(), attr) {
				t.Errorf("missing %q for active=%v", attr, on)
			}
		}
		if !strings.Contains(b.String(), "配置模型与预设") || strings.Contains(b.String(), "保存模型映射") {
			t.Fatal("missing original editor")
		}
		if strings.Contains(b.String(), `value="cpr">切换到 CPR</button>`) == on || strings.Contains(b.String(), `value="cpa">切回 CPA / CPAMP</button>`) != on || !strings.Contains(b.String(), `action="/admin/relay"`) {
			t.Fatalf("unexpected switch control, active=%v", on)
		}
	}
}
