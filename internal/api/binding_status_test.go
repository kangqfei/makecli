// [INPUT]: 公开契约绑定状态样例、非法状态与禁止的保险箱动作。
// [OUTPUT]: 验证客户端严格拒绝未知字段和非法值，回看请求不出网。
// [POS]: internal/api 的绑定诊断与权限边界回归。
// [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestBindingStatusContract(t *testing.T) {
	for _, ref := range []string{"valid", "invalid", "unverified", "not_applicable"} {
		for _, conn := range []string{"untested", "reachable", "unreachable"} {
			input := BindingStatus{State: "active", ReferenceStatus: ref, Connectivity: conn, CheckedAt: "2026-12-24T08:00:00Z"}
			raw, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			var status BindingStatus
			if err := json.Unmarshal(raw, &status); err != nil || status.ReferenceStatus != ref || status.Connectivity != conn || status.CheckedAt != input.CheckedAt {
				t.Fatalf("%s / %s: %v", ref, conn, err)
			}
		}
	}
	for _, raw := range []string{
		`{"state":"active","extra":true}`,
		`{"state":"active","referenceStatus":"reachable"}`,
		`{"state":"active","connectivity":"valid"}`,
		`{"state":"active","checkedAt":"yesterday"}`,
		`{"state":"active","checkedAt":"2026-02-30T00:00:00Z"}`,
		`{"state":"active","checkedAt":"2026-12-24T08:00:00"}`,
		`{"state":"active","referenceStatus":null}`,
		`{"state":"active","connectivity":""}`,
		`{"state":"active","State":"disabled"}`,
		`{"state":"active","endpoint":{"serverURL":"https://example.com","unknown":"canary"}}`,
		`{"state":"active\u001b[31m"}`,
		`{"state":"pending","feishuPublishState":"pending\u2028_approval"}`,
		`{}`,
	} {
		var plugin AgentPlugin
		if err := json.Unmarshal([]byte(`{"bindingStatus":`+raw+`}`), &plugin); err == nil || strings.Contains(err.Error(), "canary") {
			t.Fatalf("invalid binding accepted or reflected: %s", raw)
		}
	}
}

func TestVaultRejectsRevealBeforeTransport(t *testing.T) {
	for _, target := range []string{"Vault.RevealCredentialField", "vault.revealcredentialfield", "Vault.Unknown"} {
		if _, err := vaultDo[any](context.Background(), nil, "app", target, nil, true); err == nil {
			t.Fatal("unsupported vault action accepted")
		}
	}
}
