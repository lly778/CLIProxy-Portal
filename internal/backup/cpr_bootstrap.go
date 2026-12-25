package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Cold recovery only supports the reviewed 3.69 deployment. Existing installs
// continue to use the host's approved templates and running image identities.
const (
	cprCompose       = cprPrefix + "compose.yaml"
	cprPortalCompose = cprPrefix + "compose.relay.yaml"
	cprBatchLabel    = "xyz.lly778.portal.restore-batch"
	cprComposeDigest = "3018b7999985234c5e09231438e6727010e5e30e039622ec8d1e187654f762a9"
	cprOverlayDigest = "e15c83ffb9f6200dcfcd4c69be13f6a9cd2c310ca7c054e1a94a8fae626b8eca"
)

var cprBootstrapImages = map[string]string{
	cprApp:   "ghcr.io/zyycn/codex-proxy-rs@sha256:3a807d49a9657ad2a3a22f07da58b5c5e41f4bad28d183c26d7956ad5c65bd71",
	cprDB:    "postgres@sha256:194e55feb2597b1465dbee81cc9fd8d204566cd2eb42c8d22fd6c931a38781b1",
	cprCache: "redis@sha256:7958cfbb9d152f87dadfbc89f1b0b15938f0b81ff8982feb327476f4911935c3",
}
var cprServices = map[string]string{cprApp: "codex-proxy-rs", cprDB: "postgres", cprCache: "redis"}
var cprSafePassword = regexp.MustCompile(`^[a-zA-Z0-9._~-]{16,128}$`)

// Only the non-secret batch ID is persisted in the restore journal.
type cprBootstrap struct {
	batch    string
	password string
	services map[string]map[string]any
	document map[string]any
}

func cprDeploymentTargets() []restoreTarget {
	return []restoreTarget{
		{Path: cprFiles[cprCompose], Archive: cprCompose, Kind: "file"},
		{Path: cprOverlay, Archive: cprPortalCompose, Kind: "file"},
	}
}

func cprApprovedTemplate(data []byte, digest string) bool {
	return fmt.Sprintf("%x", sha256.Sum256(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")))) == digest
}

func cprServiceSecrets(data []byte) (string, string, error) {
	var cfg struct {
		Store    struct{ Database, Redis struct{ Password string } }
		Services map[string]any
	}
	invalid := errors.New("CPR 备份中的服务配置与批准版本不一致")
	if len(data) > 1<<20 || yaml.Unmarshal(data, &cfg) != nil {
		return "", "", invalid
	}
	pg, redis := cfg.Store.Database.Password, cfg.Store.Redis.Password
	if !cprSafePassword.MatchString(pg) || !cprSafePassword.MatchString(redis) {
		return "", "", invalid
	}
	expected := map[string]any{
		"app-runtime":          map[string]any{"environment": map[string]any{"GLIBC_TUNABLES": ""}},
		"postgres-credentials": map[string]any{"environment": map[string]any{"POSTGRES_PASSWORD": pg}},
		"redis-credentials": map[string]any{
			"command":     []any{"redis-server", "--appendonly", "yes", "--requirepass", redis},
			"healthcheck": map[string]any{"test": []any{"CMD", "redis-cli", "--no-auth-warning", "-a", redis, "ping"}},
		},
	}
	if !reflect.DeepEqual(cfg.Services, expected) {
		return "", "", invalid
	}
	return pg, redis, nil
}

func readCPRBootstrap(dir string) (*cprBootstrap, error) {
	read := func(name string) ([]byte, error) { return os.ReadFile(filepath.Join(dir, filepath.FromSlash(name))) }
	compose, err := read(cprCompose)
	overlay, e := read(cprPortalCompose)
	if err != nil || e != nil || !cprApprovedTemplate(compose, cprComposeDigest) || !cprApprovedTemplate(overlay, cprOverlayDigest) {
		return nil, errors.New("CPR 部署模板不在新机重建的批准版本内")
	}
	data, err := read(cprConfig)
	if err != nil {
		return nil, errors.New("CPR 配置不可用")
	}
	pg, redis, err := cprServiceSecrets(data)
	if err != nil {
		return nil, err
	}
	b := &cprBootstrap{password: pg, services: map[string]map[string]any{}}
	if yaml.Unmarshal(compose, &b.document) != nil {
		return nil, errors.New("无法解析内置批准的 CPR 模板")
	}
	// Only the exact approved template reaches these assertions. Never let
	// Compose process archived extends, build directives, or image overrides.
	services := b.document["services"].(map[string]any)
	for name, service := range cprServices {
		spec := services[service].(map[string]any)
		delete(spec, "extends")
		delete(spec, "build")
		spec["image"] = cprBootstrapImages[name]
		b.services[name] = spec
	}
	b.services[cprApp]["environment"].(map[string]any)["GLIBC_TUNABLES"] = ""
	b.services[cprDB]["environment"].(map[string]any)["POSTGRES_PASSWORD"] = pg
	b.services[cprCache]["command"] = []string{"redis-server", "--appendonly", "yes", "--requirepass", redis}
	b.services[cprCache]["healthcheck"].(map[string]any)["test"] = []string{"CMD", "redis-cli", "--no-auth-warning", "-a", redis, "ping"}
	return b, nil
}

func (b *cprBootstrap) compose(ctx context.Context, create bool) error {
	if b.batch == "" || len(b.services) != 3 {
		return errors.New("CPR 重建事务不完整")
	}
	for _, spec := range b.services {
		spec["labels"] = map[string]string{cprBatchLabel: b.batch}
	}
	data, err := json.Marshal(b.document)
	if err != nil {
		return errors.New("CPR 重建模板生成失败")
	}
	args := []string{"compose", "--env-file", "/dev/null", "--project-name", "codex-proxy-rs", "--project-directory", cprRoot + "/deploy", "--file", "-"}
	if create {
		args = append(args, "create", "--no-build", "--pull", "never", "--no-recreate")
	} else {
		args = append(args, "config", "--quiet")
	}
	cmd := cprDocker(ctx, args...)
	cmd.Stdin = bytes.NewReader(data)
	if cmd.Run() != nil {
		return errors.New("CPR 固定镜像部署配置校验或容器创建失败")
	}
	return nil
}

// Verify ownership before stopping or removing anything, even when resuming
// after an interruption halfway through Compose creation.
func (d *dockerPortal) coldContainers(ctx context.Context) ([]string, error) {
	names, err := d.containerNames(ctx)
	if err != nil {
		return nil, err
	}
	var owned []string
	for _, name := range []string{cprApp, cprCache, cprDB} {
		if !names[name] {
			continue
		}
		info, e := d.inspectContainer(ctx, name)
		if e != nil || d.cprCold.batch == "" || info.Labels[cprBatchLabel] != d.cprCold.batch ||
			info.Labels["com.docker.compose.project"] != "codex-proxy-rs" || info.Labels["com.docker.compose.service"] != cprServices[name] {
			return nil, errors.New("发现其他 CPR 容器，不能自动重建或回退")
		}
		owned = append(owned, name)
	}
	return owned, nil
}

func (d *dockerPortal) prepareColdCPR(ctx context.Context) error {
	if _, err := d.coldContainers(ctx); err != nil {
		return err
	}
	peers, e := d.output(ctx, "ps", "--all", "--filter", "label=com.docker.compose.project=codex-proxy-rs", "--format", "{{.Names}}")
	if e != nil || len(bytes.TrimSpace(peers)) != 0 {
		return errors.New("CPR 部署项目已存在或无法确认")
	}
	for _, target := range append(cprTargets(), cprDeploymentTargets()...) {
		_, e := os.Lstat(target.Path)
		if os.IsNotExist(e) {
			continue
		}
		if target.Path == cprOverlay && trustedDeploymentFile(cprOverlay) == nil {
			if data, err := os.ReadFile(cprOverlay); err == nil && cprApprovedTemplate(data, cprOverlayDigest) {
				continue
			}
		}
		return errors.New("已有 CPR 数据或配置，请核实原部署后再恢复")
	}
	h := hostInstaller{}
	for _, dir := range []string{cprRoot, cprRoot + "/deploy", cprRuntime, filepath.Dir(cprAdmin)} {
		if err := h.directory(dir, 0700); err != nil {
			return err
		}
	}
	logs := cprRuntime + "/logs"
	if err := h.directory(logs, 0700); err != nil {
		return err
	}
	entries, err := os.ReadDir(logs)
	if err != nil || len(entries) != 0 || os.Chown(logs, 10001, 10001) != nil {
		return errors.New("CPR 日志目录不为空或无法建立")
	}
	for _, image := range cprBootstrapImages {
		args := []string{"image", "inspect", "--format", "{{.Id}}", image}
		id, e := d.output(ctx, args...)
		if e != nil {
			if _, e = d.output(ctx, "pull", image); e != nil {
				return errors.New("无法获取固定版本的 CPR 镜像")
			}
			id, e = d.output(ctx, args...)
		}
		if e != nil || !cprImageID.MatchString(strings.TrimSpace(string(id))) {
			return errors.New("CPR 镜像摘要验证失败")
		}
	}
	return nil
}

func (d *dockerPortal) startColdCPR(ctx context.Context) error {
	owned, err := d.coldContainers(ctx)
	if err != nil {
		return err
	}
	if d.rollingBack {
		for _, name := range owned {
			if _, e := d.output(ctx, "rm", name); e != nil {
				return errors.New("新建的 CPR 容器回退失败")
			}
		}
		return nil
	}
	if len(owned) == 0 {
		if err := d.cprCold.compose(ctx, true); err != nil {
			return err
		}
		owned, err = d.coldContainers(ctx)
	}
	if err != nil || len(owned) != 3 {
		return errors.New("CPR 重建容器不完整")
	}
	return d.startCPR(ctx)
}
