package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Use the exact images of the installed containers. The temporary instances
// have no network or live mounts. Neither credentials nor raw process output
// are passed through the command line, logs or restore status.
const cprPGScript = `
umask 077
IFS= read -r PGPASSWORD
export PGPASSWORD PGDATA=/var/lib/postgresql/18/docker
printf '%s\n' "$PGPASSWORD" >/tmp/password
initdb -D "$PGDATA" -U codex_proxy --encoding=UTF8 --auth-local=scram-sha-256 --auth-host=scram-sha-256 --pwfile=/tmp/password </dev/null
rm /tmp/password
printf "%s\n" "listen_addresses = '*'" >> "$PGDATA/postgresql.conf"
printf '%s\n' 'host all all all scram-sha-256' >> "$PGDATA/pg_hba.conf"
pg_ctl -D "$PGDATA" -o "-k /tmp -c listen_addresses= -c shared_buffers=16MB" -l /tmp/postgres.log -w start </dev/null
export PGHOST=/tmp PGUSER=codex_proxy
createdb codex_proxy </dev/null
pg_restore --no-owner --no-acl --exit-on-error --dbname=codex_proxy
psql -X -v ON_ERROR_STOP=1 -d codex_proxy -c "SELECT 1 FROM public.provider_accounts LIMIT 0; SELECT 1 FROM public.client_api_keys LIMIT 0; SELECT 1 FROM public.runtime_settings LIMIT 0"
pg_ctl -D "$PGDATA" -m fast -w stop
`

// Redis prefers AOF at boot. Rebuild it from the validated RDB before swapping
// directories, otherwise an appendonly-enabled instance can start empty.
const cprRedisScript = `
redis-check-rdb /data/dump.rdb
redis-server --dir /data --bind 127.0.0.1 --save "" --appendonly no --daemonize yes --logfile /tmp/redis.log --pidfile /tmp/redis.pid
i=0
until [ "$(redis-cli ping 2>/dev/null)" = PONG ]; do i=$((i+1)); [ "$i" -lt 300 ]; sleep .2; done
[ "$(redis-cli config set appendonly yes)" = OK ]
i=0
while :; do
  state=$(redis-cli info persistence)
  if [ -s /data/appendonlydir/appendonly.aof.manifest ] && echo "$state" | grep -q '^aof_rewrite_in_progress:0' && echo "$state" | grep -q '^aof_last_bgrewrite_status:ok'; then break; fi
  i=$((i+1)); [ "$i" -lt 600 ]; sleep .2
done
redis-cli shutdown nosave
`

var cprImageID = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

func stageCPRVolume(ctx context.Context, archive, src, dst string, cold *cprBootstrap) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	if err := os.Mkdir(dst, 0700); err != nil {
		return err
	}
	container, mount, script, group := cprDB, "/var/lib/postgresql", cprPGScript, 999
	var stdin io.Reader
	if archive == cprRDB {
		container, mount, script, group = cprCache, "/data", cprRedisScript, 1000
		dump := filepath.Join(dst, "dump.rdb")
		if err := copyRegular(ctx, src, dump); err != nil {
			return err
		}
		if err := os.Chown(dump, 999, group); err != nil {
			return err
		}
	} else if archive == cprDump {
		var password string
		if cold != nil {
			password = cold.password
		} else {
			info, err := (&dockerPortal{}).inspectContainer(ctx, cprDB)
			if err != nil {
				return err
			}
			for _, env := range info.Env {
				if v, ok := strings.CutPrefix(env, "POSTGRES_PASSWORD="); ok {
					password = v
				}
			}
		}
		if password == "" || strings.ContainsAny(password, "\r\n") {
			return errors.New("CPR PostgreSQL 凭据不可用")
		}
		dump, err := os.Open(src)
		if err != nil {
			return err
		}
		defer dump.Close()
		stdin = io.MultiReader(strings.NewReader(password+"\n"), dump)
	} else {
		return errors.New("未知 CPR 数据卷")
	}
	if err := os.Chown(dst, 999, group); err != nil {
		return err
	}
	if err := runCPRIsolated(ctx, container, dst, mount, group, script, stdin, nil, cold); err != nil {
		return errors.New("CPR 隔离恢复验证失败 " + archive)
	}
	if _, err := dataSize(dst); err != nil {
		return err
	}
	return syncDirectory(dst)
}

// Only mount a private working directory, never the installed data directory.
func runCPRIsolated(ctx context.Context, container, dst, mount string, group int, script string, stdin io.Reader, stdout io.Writer, cold *cprBootstrap) error {
	args := []string{"inspect", "--format", "{{.Image}}", container}
	if cold != nil {
		args = []string{"image", "inspect", "--format", "{{.Id}}", cprBootstrapImages[container]}
	}
	output, err := dockerOutput(ctx, args...)
	image := strings.TrimSpace(string(output))
	if err != nil || !cprImageID.MatchString(image) {
		return errors.New("无法确认本机 CPR 数据库镜像")
	}
	cid := dst + ".cid"
	defer func() {
		defer os.Remove(cid)
		if data, e := os.ReadFile(cid); e == nil && cprImageID.MatchString("sha256:"+string(data)) {
			clean, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			_, _ = dockerOutput(clean, "rm", "-f", string(data))
		}
	}()
	cmd := cprDocker(ctx, "run", "--rm", "--cidfile", cid, "--network=none", "--pull=never", "--read-only", "--tmpfs", "/tmp:rw,nosuid,nodev,size=32m", "--memory=256m", "--cpus=0.5", "--pids-limit=96", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--user", fmt.Sprintf("999:%d", group), "-i", "--volume", dst+":"+mount, "--entrypoint", "sh", image, "-ec", script)
	cmd.Stdin, cmd.Stdout = stdin, stdout
	return cmd.Run()
}

func stageCPRTarget(ctx context.Context, target restoreTarget, src, dst string, cold *cprBootstrap) error {
	var err error
	switch target.Archive {
	case cprDump, cprRDB:
		err = stageCPRVolume(ctx, target.Archive, src, dst, cold)
	case cprData:
		err = copyAuths(ctx, src, dst)
		if err == nil {
			err = os.Mkdir(filepath.Join(dst, "backup-staging"), 0700)
		}
	default:
		err = copyRegular(ctx, src, dst)
	}
	if err != nil {
		return err
	}
	return prepareTarget(target, dst)
}

func verifyCPRVolumes(ctx context.Context, dir string) error {
	if err := verifyCPRConfig(dir); err != nil {
		return err
	}
	return verifyCPRStaging(ctx, dir, nil)
}
func verifyCPRStaging(ctx context.Context, dir string, cold *cprBootstrap) error {
	tmp, err := os.MkdirTemp(cprRuntime, ".verify-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	targets := cprTargets()
	if cold != nil {
		targets = append(targets, cprDeploymentTargets()...)
	}
	for _, target := range targets {
		target.Exists = true
		if err = stageCPRTarget(ctx, target, filepath.Join(dir, filepath.FromSlash(target.Archive)), filepath.Join(tmp, filepath.Base(target.Archive)), cold); err != nil {
			return err
		}
	}
	return nil
}

// CheckCPR verifies the live snapshot pipeline without publishing, stopping
// production services, or writing to a live data directory.
func CheckCPR(ctx context.Context, file string, bootstrap bool) error {
	p, err := loadRestorePolicyForMode(file, CPRRestoreMode)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(cprRuntime, ".snapshot-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if _, err = cprSnapshot(ctx, p, tmp); err != nil {
		return err
	}
	if bootstrap {
		cold, err := readCPRBootstrap(tmp)
		if err != nil {
			return err
		}
		cold.batch = "check-cpr"
		if err = cold.compose(ctx, false); err != nil {
			return err
		}
		return verifyCPRStaging(ctx, tmp, cold)
	}
	return verifyCPRVolumes(ctx, tmp)
}

func (d *dockerPortal) startCPR(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	for _, name := range []string{cprDB, cprCache, cprApp} {
		if _, e := d.output(ctx, "start", name); e != nil {
			return errors.New("CPR 容器启动失败")
		}
		for {
			info, e := d.inspectContainer(ctx, name)
			if e == nil && info.State.Running && info.State.Health != nil && info.State.Health.Status == "healthy" {
				break
			}
			select {
			case <-ctx.Done():
				return errors.New("CPR 容器健康检查失败")
			case <-time.After(time.Second):
			}
		}
	}
	key, err := os.ReadFile(cprAdmin)
	if err != nil {
		return errors.New("CPR 管理凭据不可用")
	}
	client := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://127.0.0.1:8080/api/admin/client-keys?limit=1", nil)
	req.Header.Set("X-API-Key", strings.TrimSpace(string(key)))
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("CPR 管理接口不可用")
	}
	defer resp.Body.Close()
	var reply struct{ Code *int }
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply) != nil || reply.Code == nil || (*reply.Code != 0 && *reply.Code != 200) {
		return errors.New("CPR 管理凭据验证失败")
	}
	return nil
}
