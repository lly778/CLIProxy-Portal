package backup

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Optional Docker integration check. Use only synthetic databases in a
// private test directory. Read the installed containers' image IDs only.
func TestOfflineCPRRoundTrip(t *testing.T) {
	if os.Getenv("PORTAL_TEST_CPR_OFFLINE") != "1" {
		t.Skip("requires local CPR images and Docker")
	}
	ctx := t.Context()
	root := t.TempDir()
	const pass = "synthetic-test-password"
	env := []string{"POSTGRES_PASSWORD=" + pass, "POSTGRES_DB=codex_proxy", "POSTGRES_USER=codex_proxy", "PGDATA=/var/lib/postgresql/18/docker"}
	for _, item := range []struct {
		name, archive, folder, mount, seed string
		group                              int
	}{
		{cprDB, cprDump, "postgres", "/var/lib/postgresql", `
export PGDATA=/var/lib/postgresql/18/docker PGHOST=/tmp PGUSER=codex_proxy
initdb -D "$PGDATA" -U codex_proxy --encoding=UTF8 --auth=trust </dev/null
pg_ctl -D "$PGDATA" -o "-k /tmp -c listen_addresses= -c shared_buffers=16MB" -l /tmp/postgres.log -w start </dev/null
createdb codex_proxy
psql -X -v ON_ERROR_STOP=1 -d codex_proxy -c 'CREATE TABLE client_api_keys(id int); CREATE TABLE provider_accounts(id int); CREATE TABLE runtime_settings(id int); INSERT INTO runtime_settings VALUES (42);'
pg_ctl -D "$PGDATA" -m fast -w stop`, 999},
		{cprCache, cprRDB, "redis", "/data", `
redis-server --dir /data --bind 127.0.0.1 --save "" --appendonly yes --daemonize yes --logfile /tmp/redis.log --pidfile /tmp/redis.pid
i=0
until [ "$(redis-cli ping 2>/dev/null)" = PONG ]; do i=$((i+1)); [ "$i" -lt 100 ]; sleep .1; done
test "$(redis-cli save)" = OK
test "$(redis-cli set test aof-only)" = OK
redis-cli shutdown nosave`, 1000},
	} {
		t.Run(item.folder, func(t *testing.T) {
			src := filepath.Join(root, item.folder)
			if err := os.Mkdir(src, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chown(src, 999, item.group); err != nil {
				t.Fatal(err)
			}
			if err := runCPRIsolated(ctx, item.name, src, item.mount, item.group, item.seed, nil, nil, nil); err != nil {
				t.Fatal("seed", err)
			}
			var dump bytes.Buffer
			if err := exportStoppedCPR(ctx, root, item.name, env, &dump); err != nil {
				t.Fatal(err)
			}
			if item.name == cprCache && !bytes.Contains(dump.Bytes(), []byte("aof-only")) {
				t.Fatal("lost AOF write")
			}
			file := src + ".dump"
			if err := os.WriteFile(file, dump.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			dst := src + ".restored"
			if err := stageCPRVolume(ctx, item.archive, file, dst, &cprBootstrap{password: pass}); err != nil {
				t.Fatal(err)
			}
			if item.name == cprDB {
				check := strings.Replace(offlinePGDump, "pg_dump -Fc --no-owner --no-acl -d codex_proxy </dev/null", `test "$(psql -X -At -d codex_proxy -c 'SELECT id FROM runtime_settings')" = 42`, 1)
				if err := runCPRIsolated(ctx, cprDB, dst, item.mount, item.group, check, strings.NewReader(pass+"\n"), nil, nil); err != nil {
					t.Fatal("missing restored row", err)
				}
			}
		})
	}
}
