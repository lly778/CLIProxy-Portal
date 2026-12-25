package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	CPRRestoreMode = "restore-cpr"
	cprRoot        = "/root/codex-proxy-rs"
	cprRuntime     = cprRoot + "/.runtime"
	cprAdmin       = defaultPortalRoot + "/secrets/cpr_admin_key"
	cprOverlay     = defaultPortalRoot + "/compose.relay.yaml"
	cprApp         = "codex-proxy-rs-codex-proxy-rs-1"
	cprDB          = "codex-proxy-rs-postgres-1"
	cprCache       = "codex-proxy-rs-redis-1"
	cprPrefix      = "upstream/cpr/"
	cprDump        = cprPrefix + "postgres.dump"
	cprRDB         = cprPrefix + "redis.rdb"
	cprData        = cprPrefix + "data"
	cprConfig      = cprPrefix + "config.yaml"
)

// Only these files belong to the snapshot. Never copy live database volumes,
// application logs, or the CPR backup staging area into the encrypted archive.
var cprFiles = map[string]string{
	cprDump: "", cprRDB: "",
	cprData + "/identity_hmac_secret": cprRuntime + "/data/identity_hmac_secret",
	cprConfig:                         cprRoot + "/deploy/config.yaml",
	cprPrefix + "compose.yaml":        cprRoot + "/deploy/compose.yaml",
	cprPrefix + "compose.relay.yaml":  cprOverlay,
	cprPrefix + "admin_key":           cprAdmin,
}

func cprInstalled() bool {
	_, err := os.Lstat(cprAdmin)
	_, configErr := os.Lstat(cprFiles[cprConfig])
	return !os.IsNotExist(err) || !os.IsNotExist(configErr)
}

func cprTargets() []restoreTarget {
	return []restoreTarget{
		{Path: cprRuntime + "/postgres", Archive: cprDump, Kind: "directory"},
		{Path: cprRuntime + "/redis", Archive: cprRDB, Kind: "directory"},
		{Path: cprRuntime + "/data", Archive: cprData, Kind: "directory"},
		{Path: cprFiles[cprConfig], Archive: cprConfig, Kind: "file"},
		{Path: cprAdmin, Archive: cprPrefix + "admin_key", Kind: "file"},
	}
}

func cprBundle(dir string) (bool, error) {
	base := filepath.Join(dir, filepath.FromSlash(cprPrefix))
	info, err := os.Lstat(base)
	if os.IsNotExist(err) {
		return false, nil
	}
	invalid := errors.New("CPR 备份缺少文件或快照格式无效")
	if err != nil || !info.IsDir() {
		return false, invalid
	}
	count := 0
	err = filepath.WalkDir(base, func(file string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return invalid
		}
		name, e := filepath.Rel(dir, file)
		if e != nil {
			return invalid
		}
		name = filepath.ToSlash(name)
		if entry.IsDir() && (file == base || name == cprData) {
			return nil
		}
		if _, ok := cprFiles[name]; !ok {
			return invalid
		}
		st, e := entry.Info()
		if e != nil || !st.Mode().IsRegular() || st.Size() == 0 {
			return invalid
		}
		switch name {
		case cprDump, cprRDB:
			f, e := os.Open(file)
			if e != nil {
				return invalid
			}
			var header [5]byte
			_, e = io.ReadFull(f, header[:])
			f.Close()
			if e != nil || (name == cprDump && string(header[:]) != "PGDMP") || (name == cprRDB && string(header[:]) != "REDIS") {
				return invalid
			}
		case cprData + "/identity_hmac_secret":
			if st.Size() != 64 {
				return invalid
			}
		default:
			if st.Size() > 1<<20 {
				return invalid
			}
		}
		count++
		return nil
	})
	if err != nil || count != len(cprFiles) {
		return false, invalid
	}
	return true, nil
}

// Compose is executable host policy. Compare with the installed templates, never
// execute uploaded Compose files. Keep the installed DB connection and service
// definitions, including passwords used by the existing Docker containers.
func verifyCPRConfig(dir string) error {
	for _, name := range []string{cprPrefix + "compose.yaml", cprPrefix + "compose.relay.yaml", cprConfig} {
		local := cprFiles[name]
		if trustedDeploymentFile(local) != nil {
			return errors.New("CPR 部署文件权限无效")
		}
		current, err := os.ReadFile(local)
		archived, e := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil || e != nil {
			return errors.New("CPR 部署配置无法读取")
		}
		if name != cprConfig {
			if !bytes.Equal(current, archived) {
				return errors.New("CPR 部署模板与当前安装不匹配，未替换服务")
			}
			continue
		}
		var a, b map[string]any
		if yaml.Unmarshal(current, &a) != nil || yaml.Unmarshal(archived, &b) != nil ||
			a["store"] == nil || a["services"] == nil || !reflect.DeepEqual(a["store"], b["store"]) || !reflect.DeepEqual(a["services"], b["services"]) {
			return errors.New("CPR 存储连接或服务定义与当前安装不匹配")
		}
	}
	return nil
}

func (d *dockerPortal) verifyCPR(ctx context.Context) error {
	if !d.policy.defaultHostLayout() {
		return errors.New("CPR 需要标准宿主机部署")
	}
	for _, item := range []struct {
		name, service string
		mounts        map[string]string
	}{
		{cprApp, "codex-proxy-rs", map[string]string{"/app/.runtime/data": cprRuntime + "/data", "/app/deploy/config.yaml": cprFiles[cprConfig]}},
		{cprDB, "postgres", map[string]string{"/var/lib/postgresql": cprRuntime + "/postgres"}},
		{cprCache, "redis", map[string]string{"/data": cprRuntime + "/redis"}},
		{d.policy.Container, "cliproxy-portal", map[string]string{"/run/secrets/relay_admin": cprAdmin}},
	} {
		info, e := d.inspectContainer(ctx, item.name)
		if e != nil || info.Labels["com.docker.compose.service"] != item.service ||
			(item.name != d.policy.Container && info.Labels["com.docker.compose.project"] != "codex-proxy-rs") {
			return errors.New("CPR 容器与批准的部署不匹配")
		}
		for _, m := range info.Mounts {
			if src, ok := item.mounts[m.Destination]; ok && m.Type == "bind" && m.Source == src {
				delete(item.mounts, m.Destination)
			}
		}
		if len(item.mounts) > 0 {
			return errors.New("CPR 数据或管理密钥挂载不匹配")
		}
	}
	return nil
}

func cprDocker(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "docker", append([]string{"--host", "unix:///var/run/docker.sock"}, args...)...)
}

// The application currently persists only an identity secret. Refuse to
// silently omit new files or replace them during a future version upgrade.
func checkCPRData() error {
	entries, err := os.ReadDir(cprRuntime + "/data")
	if err != nil {
		return errors.New("CPR 运行数据目录不可读")
	}
	for _, entry := range entries {
		if entry.Name() == "identity_hmac_secret" && entry.Type().IsRegular() {
			continue
		}
		if entry.Name() == "backup-staging" && entry.IsDir() {
			continue
		}
		return errors.New("CPR 运行目录存在未知数据，请先核对备份范围")
	}
	return nil
}

func cprSnapshot(ctx context.Context, p PortalRestorePolicy, work string) ([]Source, error) {
	if err := checkCPRData(); err != nil {
		return nil, err
	}
	d := &dockerPortal{policy: p}
	if err := d.verifyCPR(ctx); err != nil {
		return nil, err
	}
	raw, err := d.output(ctx, "inspect", "--format", "{{json .Args}}", cprCache)
	var args []string
	if err != nil || json.Unmarshal(raw, &args) != nil {
		return nil, errors.New("无法读取 CPR Redis 配置")
	}
	var password string
	for i, v := range args {
		if v == "--requirepass" && i+1 < len(args) {
			password = args[i+1]
		}
	}
	if password == "" || strings.ContainsAny(password, "\r\n") {
		return nil, errors.New("CPR Redis 凭据不可用")
	}
	var sources []Source
	for name, src := range cprFiles {
		dst := filepath.Join(work, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			return nil, err
		}
		if src != "" {
			real, e := filepath.EvalSymlinks(src)
			if e != nil || real != src || copyRegular(ctx, src, dst) != nil {
				return nil, errors.New("CPR 配置或身份凭据快照失败")
			}
		} else {
			cmd := cprDocker(ctx, "exec", "-i", cprDB, "sh", "-ec", `export PGPASSWORD="$POSTGRES_PASSWORD"; exec pg_dump -Fc --no-owner --no-acl -U "$POSTGRES_USER" -d "$POSTGRES_DB"`)
			if name == cprRDB {
				cmd = cprDocker(ctx, "exec", "-i", cprCache, "sh", "-ec", `IFS= read -r REDISCLI_AUTH; export REDISCLI_AUTH; exec redis-cli --rdb -`)
				cmd.Stdin = strings.NewReader(password + "\n")
			}
			file, e := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if e != nil {
				return nil, e
			}
			cmd.Stdout = &limitedWriter{remaining: maxArchiveSize, writer: &spaceCheckedWriter{
				writer: file, check: func(required int64) error { return requireSpace(work, required) },
			}}
			e = cmd.Run()
			if file.Close() != nil || e != nil {
				return nil, errors.New("CPR 导出失败 " + name)
			}
		}
		sources = append(sources, Source{Path: dst, Name: name, Required: true})
	}
	if _, err := cprBundle(work); err != nil {
		return nil, err
	}
	return sources, verifyCPRConfig(work)
}
