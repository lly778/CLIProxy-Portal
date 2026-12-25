package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCPRApprovedBootstrap(t *testing.T) {
	overlay, err := os.ReadFile(filepath.Join("..", "..", "compose.relay.yaml"))
	if err != nil || !cprApprovedTemplate(overlay, cprOverlayDigest) || cprApprovedTemplate(append(overlay, '!'), cprOverlayDigest) {
		t.Fatal("unexpected portal overlay", err)
	}
	data := `store:
  database:
    password: &pg '0123456789abcdef'
  redis:
    password: &redis 'abcdef0123456789'
services:
  app-runtime:
    environment: {GLIBC_TUNABLES: ''}
  postgres-credentials:
    environment: {POSTGRES_PASSWORD: *pg}
  redis-credentials:
    command: [redis-server, --appendonly, 'yes', --requirepass, *redis]
    healthcheck:
      test: [CMD, redis-cli, --no-auth-warning, -a, *redis, ping]
`
	pg, redis, err := cprServiceSecrets([]byte(data))
	if err != nil || pg != "0123456789abcdef" || redis != "abcdef0123456789" {
		t.Fatal("valid config rejected", err)
	}
	for _, bad := range []string{
		data + "  other: {privileged: true}\n",
		strings.Replace(data, "app-runtime:", "app-runtime:\n    privileged: true", 1),
		strings.Replace(data, pg, "$"+pg, 1),
		strings.Replace(data, "*pg", "different", 1),
	} {
		if _, _, err := cprServiceSecrets([]byte(bad)); err == nil {
			t.Fatal("untrusted service settings allowed")
		}
	}
	// Recovery state must not persist database credentials.
	blob, err := json.Marshal(&cprBootstrap{password: pg})
	if err != nil || strings.Contains(string(blob), pg) {
		t.Error("database password could enter journal")
	}
	if _, err := readCPRBootstrap(t.TempDir()); err == nil {
		t.Fatal("missing template accepted")
	}
}

func TestCPRBootstrapRollbackOnlyRemovesOwnedContainers(t *testing.T) {
	batch := "restore-rollback-11"
	var removed []string
	d := &dockerPortal{cprCold: &cprBootstrap{batch: batch}, rollingBack: true}
	d.execute = func(ctx context.Context, args ...string) ([]byte, error) {
		name := args[len(args)-1]
		switch args[0] {
		case "ps":
			return []byte(cprDB + "\n" + cprCache + "\n"), nil
		case "inspect":
			return json.Marshal(portalInspection{Labels: map[string]string{
				"com.docker.compose.project": "codex-proxy-rs", "com.docker.compose.service": cprServices[name], cprBatchLabel: batch,
			}})
		case "rm":
			removed = append(removed, name)
			return nil, nil
		}
		return nil, fmt.Errorf("unexpected operation %q", args[0])
	}
	d.cprCold.batch = "other"
	if err := d.startColdCPR(t.Context()); err == nil || len(removed) != 0 {
		t.Fatal("unrelated container affected", err)
	}
	d.cprCold.batch = batch
	if err := d.startColdCPR(t.Context()); err != nil || len(removed) != 2 || removed[0] != cprCache || removed[1] != cprDB {
		t.Fatal("partial deployment not rolled back", removed, err)
	}
}
