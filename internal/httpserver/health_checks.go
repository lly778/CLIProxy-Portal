package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"cliproxy-portal/internal/webui"
)

type databaseSpace struct {
	main int64
	wal  int64
	shm  int64
}

func (s *Server) keyReconcileHealthView() webui.HealthCheckView {
	status := s.Keys.LastReconcileStatus()
	v := webui.HealthCheckView{Component: "Key 对账", Status: "warning", StatusLabel: "未检查", Metric: "等待检查", Message: "尚未完成 Key 对账", CheckedAt: "—"}
	if status.CheckedAt.IsZero() {
		return v
	}
	v.CheckedAt = s.formatTime(status.CheckedAt)
	if status.Retrying {
		v.StatusLabel = "正在重试"
		v.Metric, v.Message = "正在重试", "对账未完成，系统将自动重试"
		if status.Difference != "" {
			v.Metric, v.Message = "存在差异", status.Difference
		}
	} else if status.Difference != "" {
		v.StatusLabel, v.Metric, v.Message = "需关注", "部分同步", status.Difference
	} else {
		v.Status, v.StatusLabel = "healthy", "正常"
		v.Metric, v.Message = "对账正常", "门户与上游 Key 状态已同步"
		if status.SingleBackend != "" {
			v.Message = "门户已核对 " + status.SingleBackend + " 的有效 Key"
		} else if s.Keys.Relay != nil {
			v.Message = "门户已核对 CPA 和 CPR 的有效 Key"
		}
	}
	return v
}

func (s databaseSpace) total() int64 { return s.main + s.wal + s.shm }

func readDatabaseSpace(path string) (databaseSpace, error) {
	if strings.TrimSpace(path) == "" {
		return databaseSpace{}, errors.New("database path is empty")
	}
	var space databaseSpace
	for index, suffix := range []string{"", "-wal", "-shm"} {
		info, err := os.Stat(path + suffix)
		if os.IsNotExist(err) && index != 0 {
			continue
		}
		if err != nil {
			return databaseSpace{}, err
		}
		if !info.Mode().IsRegular() {
			return databaseSpace{}, errors.New("database component is not a regular file")
		}
		switch index {
		case 0:
			space.main = info.Size()
		case 1:
			space.wal = info.Size()
		case 2:
			space.shm = info.Size()
		}
	}
	return space, nil
}

func fileSizeLabel(size int64) string {
	switch {
	case size < 1<<10:
		return fmt.Sprintf("%d B", size)
	case size < 1<<20:
		return fmt.Sprintf("%.1f KB", float64(size)/(1<<10))
	case size < 1<<30:
		return fmt.Sprintf("%.1f MB", float64(size)/(1<<20))
	default:
		return fmt.Sprintf("%.2f GB", float64(size)/(1<<30))
	}
}

func (s *Server) databaseHealthView(ctx context.Context) webui.HealthCheckView {
	start := time.Now()
	err := s.Store.Ping(ctx)
	v := healthView("门户 SQLite", err, time.Since(start), s)
	v.Metric = "—"
	v.Latency = ""
	if err != nil {
		return v
	}
	space, err := readDatabaseSpace(s.Cfg.DatabasePath)
	if err != nil {
		v.Status, v.StatusLabel = "warning", "需关注"
		v.Message = "数据库连接正常，占用空间暂不可读取"
		return v
	}
	v.Metric = fileSizeLabel(space.total())
	v.Message = "数据库正常 · 含主文件、WAL 和 SHM"
	return v
}

func cpampDatabaseSize(raw json.RawMessage) (int64, error) {
	var size struct {
		DatabaseBytes *int64 `json:"databaseBytes"`
		WALBytes      *int64 `json:"walBytes"`
		SHMBytes      *int64 `json:"shmBytes"`
		TotalBytes    *int64 `json:"totalBytes"`
	}
	if err := json.Unmarshal(raw, &size); err != nil {
		return 0, err
	}
	if size.TotalBytes != nil {
		if *size.TotalBytes < 0 {
			return 0, errors.New("negative CPAMP database size")
		}
		return *size.TotalBytes, nil
	}
	if size.DatabaseBytes == nil || *size.DatabaseBytes < 0 {
		return 0, errors.New("CPAMP database size is unavailable")
	}
	total := *size.DatabaseBytes
	for _, part := range []*int64{size.WALBytes, size.SHMBytes} {
		if part != nil {
			if *part < 0 {
				return 0, errors.New("negative CPAMP database component size")
			}
			total += *part
		}
	}
	return total, nil
}

func (s *Server) cpampDatabaseHealthView(ctx context.Context, metrics hostLogMetrics) webui.HealthCheckView {
	start := time.Now()
	status, statusErr := s.Keys.CPAMP.Status(ctx)
	v := healthView("CPAMP SQLite", statusErr, time.Since(start), s)
	v.Metric = "—"
	if statusErr != nil {
		if _, healthErr := s.Keys.CPAMP.Health(ctx); healthErr == nil {
			v.Status, v.StatusLabel = "warning", "需关注"
			v.Message = "管理服务可达，SQLite 占用暂不可读取"
			v.Latency = time.Since(start).Round(time.Millisecond).String()
		} else if s.Keys.Relay.Active() && metrics.CPAMPHealth == "stopped" {
			v.Status, v.StatusLabel = "stopped", "已停用"
			v.Message = "CPAMP 已停用，未获取数据库占用"
			v.CheckedAt = s.formatTime(metrics.GeneratedAt)
			if n := metrics.CPAMPBytes; n != nil && *n >= 0 {
				v.StorageBytes, v.StorageSizeKnown, v.Metric = *n, true, fileSizeLabel(*n)
				v.Message = "数据库文件占用 · 含主文件、WAL 和 SHM"
			}
		}
		return v
	}
	bytes, err := cpampDatabaseSize(status.Database)
	if err != nil {
		v.Status, v.StatusLabel = "warning", "需关注"
		v.Message = "管理服务正常，SQLite 占用暂不可读取"
		return v
	}
	v.Metric = fileSizeLabel(bytes)
	v.Message = "管理服务正常 · 含主文件、WAL 和 SHM"
	return v
}

func readCaptureSpace(dir string) (int64, error) {
	if strings.TrimSpace(dir) == "" {
		return 0, errors.New("capture directory is empty")
	}
	var total int64
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	return total, err
}

func (s *Server) captureHealthView() webui.HealthCheckView {
	v := webui.HealthCheckView{Component: "交互记录存储", Metric: "—", CheckedAt: s.formatTime(time.Now())}
	if s.Cfg.GatewayListenAddr == "" {
		v.Status, v.StatusLabel, v.Message = "warning", "未启用", "网关未配置"
		return v
	}
	bytes, err := readCaptureSpace(s.Cfg.GatewayCaptureDir)
	writable := probeCaptureStorage(s.Cfg.GatewayCaptureDir)
	if err == nil {
		v.Metric = fileSizeLabel(bytes)
		v.StorageBytes, v.StorageSizeKnown = bytes, true
	}
	switch {
	case err == nil && writable:
		v.Status, v.StatusLabel, v.Message = "healthy", "正常", "加密交互文件 · 存储可写"
	case err == nil:
		v.Status, v.StatusLabel, v.Message = "error", "异常", "加密交互文件 · 存储不可写"
	default:
		v.Status, v.StatusLabel, v.Message = "error", "异常", "交互记录目录暂不可读取"
	}
	return v
}

func gatewayProbeURL(listenAddr string) (string, error) {
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil || port == "" {
		return "", errors.New("invalid gateway listen address")
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/v1/models", nil
}

func cpaProbeURL(base string) (string, error) {
	u, err := url.Parse(base)
	if err != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("invalid CPA upstream URL")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/v1/models"
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

func probeModelList(ctx context.Context, endpoint string) (int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, err
	}
	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, err
	}
	_ = response.Body.Close()
	return response.StatusCode, nil
}

func probeCaptureStorage(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	file, err := os.CreateTemp(dir, ".gateway-health-*")
	if err != nil {
		return false
	}
	name := file.Name()
	_, writeErr := file.Write([]byte{0})
	closeErr := file.Close()
	removeErr := os.Remove(name)
	return writeErr == nil && closeErr == nil && removeErr == nil
}

func (s *Server) gatewayHealthView(ctx context.Context) webui.HealthCheckView {
	v := webui.HealthCheckView{Component: "模型网关", Metric: "—", CheckedAt: s.formatTime(time.Now())}
	if s.Cfg.GatewayListenAddr == "" {
		v.Status, v.StatusLabel, v.Metric, v.Message = "warning", "未启用", "未启用", "网关未配置"
		return v
	}
	start := time.Now()
	gatewayURL, gatewayErr := gatewayProbeURL(s.Cfg.GatewayListenAddr)
	var gatewayStatus int
	if gatewayErr == nil {
		gatewayStatus, gatewayErr = probeModelList(ctx, gatewayURL)
	}
	gatewayOK := gatewayErr == nil && (gatewayStatus == http.StatusUnauthorized || gatewayStatus == http.StatusForbidden)
	v.Message = "网关鉴权正常"
	if !gatewayOK {
		v.Message = "网关请求失败"
		if gatewayErr == nil && gatewayStatus >= 200 && gatewayStatus < 400 {
			v.Message = "网关鉴权异常"
		}
	}
	v.Latency = time.Since(start).Round(time.Millisecond).String()
	if gatewayOK {
		v.Status, v.StatusLabel, v.Metric = "healthy", "正常", "服务可用"
	} else {
		v.Status, v.StatusLabel, v.Metric = "error", "异常", "需检查"
	}
	return v
}

func (s *Server) cpaUpstreamHealthView(ctx context.Context) webui.HealthCheckView {
	v := webui.HealthCheckView{Component: "CPA 上游", Metric: "—", CheckedAt: s.formatTime(time.Now())}
	if s.Keys != nil && s.Keys.Relay.Active() {
		start := time.Now()
		v.Component = "CPR 上游"
		v.Status, v.StatusLabel, v.Metric, v.Message = "error", "异常", "需检查", "CPR 健康检查未通过"
		if err := s.Keys.Relay.Health(ctx); err == nil {
			accounts, err := s.Keys.Relay.Accounts(ctx)
			if err != nil {
				v.Message = "CPR 管理接口不可用"
			} else {
				v.Status, v.StatusLabel, v.Metric, v.Message = "warning", "需关注", "无可用账号", "CPR 暂无可用上游账号"
				for _, account := range accounts {
					if account.CanServe() {
						v.Status, v.StatusLabel, v.Metric, v.Message = "healthy", "正常", "服务可用", "CPR 健康检查通过，有可用账号"
						if match, err := s.Keys.RelayMappingsMatch(ctx); err != nil {
							v.Status, v.StatusLabel, v.Metric, v.Message = "warning", "需关注", "配置待核对", "CPR 可用，模型映射暂时无法核对"
						} else if !match {
							v.Status, v.StatusLabel, v.Metric, v.Message = "warning", "需关注", "模型映射不一致", "请在上游管理核对 CPR 别名与门户模型规则"
						}
						break
					}
				}
			}
		}
		v.Latency = time.Since(start).Round(time.Millisecond).String()
		return v
	}
	if s.Cfg.CPAUpstreamURL == "" {
		v.Status, v.StatusLabel, v.Metric, v.Message = "warning", "未配置", "未配置", "未设置 CPA 上游地址"
		return v
	}
	start := time.Now()
	target := s.Cfg.CPAUpstreamURL
	endpoint, err := cpaProbeURL(target)
	var status int
	if err == nil {
		status, err = probeModelList(ctx, endpoint)
	}
	v.Latency = time.Since(start).Round(time.Millisecond).String()
	if err == nil && status >= 200 && status < 500 && status != http.StatusNotFound {
		v.Status, v.StatusLabel, v.Metric, v.Message = "healthy", "正常", "服务可用", strings.TrimSuffix(v.Component, " 上游")+" 模型接口可达"
	} else {
		v.Status, v.StatusLabel, v.Metric, v.Message = "error", "异常", "需检查", strings.TrimSuffix(v.Component, " 上游")+" 模型接口不可达"
	}
	return v
}

func (s *Server) modelUpstreamHealthView(ctx context.Context) webui.HealthCheckView {
	start := time.Now()
	v := s.cpaUpstreamHealthView(ctx)
	if s.Keys == nil || s.Keys.AGY == nil {
		return v
	}
	v.Component = "模型上游"
	cpaOK := v.Status == "healthy"
	message := "AGY 桥接服务不可达"
	agyOK := false
	_, statusErr := s.Keys.AGY.Status(ctx)
	if statusErr == nil {
		accountCtx, done := context.WithTimeout(ctx, 2*time.Second)
		account, err := s.Keys.AGYAccount(accountCtx)
		done()
		switch {
		case err != nil:
			message = "AGY 账号状态暂不可读取"
		case !account.LoggedIn:
			message = "AGY 服务可达 · 未登录"
		default:
			message = "AGY 服务可达"
			agyOK = true
		}
	}
	unconfigured := s.Cfg.CPAUpstreamURL == "" && !s.Keys.Relay.Active()
	if unconfigured {
		v.Message = message
	} else {
		v.Message += " · " + message
	}
	switch {
	case agyOK && (cpaOK || unconfigured):
		v.Status, v.StatusLabel, v.Metric = "healthy", "正常", "服务可用"
	case cpaOK || agyOK:
		v.Status, v.StatusLabel, v.Metric = "warning", "需关注", "部分可用"
	default:
		v.Status, v.StatusLabel, v.Metric = "error", "异常", "需检查"
	}
	v.Latency = time.Since(start).Round(time.Millisecond).String()
	return v
}
