package backup

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Export the same logical formats used by live backups. The temporary servers
// only see a disposable copy. Their stdout is reserved for the binary dump.
const offlinePGDump = `
export PGDATA=/var/lib/postgresql/18/docker PGHOST=/tmp PGUSER=codex_proxy
IFS= read -r PGPASSWORD
export PGPASSWORD
test "$(cat "$PGDATA/PG_VERSION")" = 18
pg_ctl -D "$PGDATA" -o "-k /tmp -c listen_addresses= -c shared_buffers=16MB" -l /tmp/postgres.log -w start </dev/null >&2
pg_dump -Fc --no-owner --no-acl -d codex_proxy </dev/null
pg_ctl -D "$PGDATA" -m fast -w stop >&2
`

// The AOF may contain committed writes absent from dump.rdb. Refuse to load
// an incomplete log or let Redis silently initialize a new empty instance.
const offlineRedisDump = `
cd /data
test -s appendonlydir/appendonly.aof.manifest
grep -q '^file ' appendonlydir/appendonly.aof.manifest
redis-check-aof appendonlydir/appendonly.aof.manifest >&2
redis-server --dir /data --bind 127.0.0.1 --save "" --appendonly yes --aof-load-truncated no --daemonize yes --logfile /tmp/redis.log --pidfile /tmp/redis.pid
i=0
until [ "$(redis-cli ping 2>/dev/null)" = PONG ]; do i=$((i+1)); [ "$i" -lt 300 ]; sleep .2; done
test "$(redis-cli save)" = OK
redis-cli shutdown nosave >&2
cat dump.rdb
`

func (d *dockerPortal) exportCPR(ctx context.Context, archive, password string, args []string, out io.Writer) error {
	container := cprDB
	if archive == cprRDB {
		container = cprCache
	}
	info, err := d.inspectContainer(ctx, container)
	if err != nil {
		return err
	}
	if !info.State.Running {
		if archive == cprRDB && !standardRedisAOF(args) {
			return errors.New("CPR Redis 离线备份需要标准 AOF 配置")
		}
		return d.whileStopped(ctx, container, info, func() error {
			return exportStoppedCPR(ctx, cprRuntime, container, info.Env, out)
		})
	}
	cmd := cprDocker(ctx, "exec", "-i", cprDB, "sh", "-ec", `export PGPASSWORD="$POSTGRES_PASSWORD"; exec pg_dump -Fc --no-owner --no-acl -U "$POSTGRES_USER" -d "$POSTGRES_DB"`)
	if archive == cprRDB {
		cmd = cprDocker(ctx, "exec", "-i", cprCache, "sh", "-ec", `IFS= read -r REDISCLI_AUTH; export REDISCLI_AUTH; exec redis-cli --rdb -`)
		cmd.Stdin = strings.NewReader(password + "\n")
	}
	cmd.Stdout = out
	if err := cmd.Run(); err != nil {
		return errors.New("CPR 导出失败 " + archive)
	}
	return nil
}

func standardRedisAOF(args []string) bool {
	enabled := false
	for i, arg := range args {
		switch strings.ToLower(arg) {
		case "--appendonly":
			enabled = i+1 < len(args) && strings.EqualFold(args[i+1], "yes")
		case "--dir", "--appenddirname", "--appendfilename":
			return false
		}
	}
	return enabled
}

func exportStoppedCPR(ctx context.Context, root, container string, env []string, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	folder, mount, script, group := "postgres", "/var/lib/postgresql", offlinePGDump, 999
	var stdin io.Reader
	switch container {
	case cprDB:
		cfg := make(map[string]string)
		for _, kv := range env {
			name, value, _ := strings.Cut(kv, "=")
			cfg[name] = value
		}
		pass := cfg["POSTGRES_PASSWORD"]
		if pass == "" || strings.ContainsAny(pass, "\r\n") || cfg["POSTGRES_USER"] != "codex_proxy" || cfg["POSTGRES_DB"] != "codex_proxy" || cfg["PGDATA"] != "/var/lib/postgresql/18/docker" {
			return errors.New("CPR PostgreSQL 离线备份配置不匹配")
		}
		stdin = strings.NewReader(pass + "\n")
	case cprCache:
		folder, mount, script, group = "redis", "/data", offlineRedisDump, 1000
	default:
		return errors.New("未知 CPR 数据容器")
	}
	src := filepath.Join(root, folder)
	if real, err := filepath.EvalSymlinks(src); err != nil || real != src {
		return errors.New("CPR 离线数据目录无效")
	}
	size, err := dataSize(src)
	if err != nil || size == 0 {
		return errors.New("CPR 离线数据目录为空或不完整")
	}
	if err := requireSpace(root, size+backupSpaceReserve); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(root, ".offline-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	dst := filepath.Join(tmp, folder)
	if err := copyAuths(ctx, src, dst); err != nil {
		return errors.New("复制 CPR 离线数据失败 " + folder)
	}
	if err := filepath.WalkDir(dst, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(path, 999, group)
	}); err != nil {
		return err
	}
	if err := runCPRIsolated(ctx, container, dst, mount, group, script, stdin, out, nil); err != nil {
		return errors.New("CPR 离线数据导出失败 " + folder)
	}
	return nil
}
