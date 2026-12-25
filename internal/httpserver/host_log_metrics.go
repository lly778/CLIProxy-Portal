package httpserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"cliproxy-portal/internal/webui"
)

const hostLogMetricsMaxAge = 5 * time.Minute

type hostLogMetrics struct {
	CPAMPHealth      string            `json:"cpamp_health"`
	CPAMPBytes       *int64            `json:"cpamp_bytes"`
	CPRHealth        map[string]string `json:"cpr_health"`
	CPRBytes         map[string]*int64 `json:"cpr_bytes"`
	GeneratedAt      time.Time         `json:"generated_at"`
	CPAMainLogBytes  *int64            `json:"cpa_main_log_bytes"`
	CPAResponseBytes *int64            `json:"cpa_response_log_bytes"`
	ContainerBytes   map[string]*int64 `json:"container_log_bytes"`
	AGYDataBytes     *int64            `json:"agy_data_bytes"`
}

func readHostLogMetrics(path string, now time.Time) (hostLogMetrics, error) {
	if strings.TrimSpace(path) == "" {
		return hostLogMetrics{}, errors.New("host log metrics path is empty")
	}
	info, err := os.Stat(path)
	if err != nil {
		return hostLogMetrics{}, err
	}
	if !info.Mode().IsRegular() || info.Size() > 4096 {
		return hostLogMetrics{}, errors.New("invalid host log metrics file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return hostLogMetrics{}, err
	}
	var metrics hostLogMetrics
	if err := json.Unmarshal(data, &metrics); err != nil {
		return hostLogMetrics{}, err
	}
	if metrics.GeneratedAt.IsZero() || now.Sub(metrics.GeneratedAt) > hostLogMetricsMaxAge || metrics.GeneratedAt.Sub(now) > time.Minute {
		return hostLogMetrics{}, errors.New("host log metrics are stale")
	}
	for _, value := range []*int64{metrics.CPAMainLogBytes, metrics.CPAResponseBytes, metrics.ContainerBytes["portal"], metrics.ContainerBytes["cpamp"], metrics.ContainerBytes["cpa"], metrics.AGYDataBytes} {
		if value != nil && *value < 0 {
			return hostLogMetrics{}, errors.New("negative host log size")
		}
	}
	return metrics, nil
}

func (s *Server) hostMetrics() hostLogMetrics {
	// Missing or stale samples must never identify a container as stopped.
	metrics, _ := readHostLogMetrics(s.Cfg.HostLogMetricsPath, time.Now())
	return metrics
}

func (s *Server) hostLogHealthViews(metrics hostLogMetrics) []webui.HealthCheckView {
	now := time.Now()
	newView := func(component string) webui.HealthCheckView {
		return webui.HealthCheckView{Component: component, Status: "warning", StatusLabel: "待采集", Metric: "—", Message: "宿主机占用数据暂不可用", CheckedAt: s.formatTime(now)}
	}
	main, responses, docker := newView("CPA 主日志"), newView("CPA 请求/响应日志"), newView("容器运行日志")
	views := []webui.HealthCheckView{main, responses, docker}
	agyConfigured := s.Keys != nil && s.Keys.AGY != nil
	if metrics.GeneratedAt.IsZero() {
		if agyConfigured {
			views = append(views, newView("AGY 数据"))
		}
		return s.appendCPRStorage(views, metrics, now)
	}
	checkedAt := s.formatTime(metrics.GeneratedAt)
	if metrics.CPAMainLogBytes != nil {
		main.StorageBytes, main.StorageSizeKnown = *metrics.CPAMainLogBytes, true
		main.Status, main.StatusLabel, main.Metric = "healthy", "正常", fileSizeLabel(*metrics.CPAMainLogBytes)
		main.Message, main.CheckedAt = "CPA main.log 文件占用", checkedAt
	}
	if metrics.CPAResponseBytes != nil {
		responses.StorageBytes, responses.StorageSizeKnown = *metrics.CPAResponseBytes, true
		responses.Status, responses.StatusLabel, responses.Metric = "healthy", "正常", fileSizeLabel(*metrics.CPAResponseBytes)
		responses.Message, responses.CheckedAt = "CPA v1-responses 日志合计", checkedAt
	}
	var total int64
	var parts []string
	allAvailable := true
	available := 0
	for _, container := range []struct{ key, label string }{{"portal", "门户"}, {"cpamp", "CPAMP"}, {"cpa", "CPA"}} {
		value := metrics.ContainerBytes[container.key]
		if value == nil {
			allAvailable = false
			parts = append(parts, container.label+" —")
			continue
		}
		total += *value
		available++
		parts = append(parts, fmt.Sprintf("%s %s", container.label, fileSizeLabel(*value)))
	}
	docker.Message, docker.CheckedAt = strings.Join(parts, " · "), checkedAt
	if allAvailable {
		docker.StorageBytes, docker.StorageSizeKnown = total, true
		docker.Status, docker.StatusLabel, docker.Metric = "healthy", "正常", fileSizeLabel(total)
	} else {
		docker.StatusLabel = "部分不可用"
		if available > 0 {
			docker.Metric = fileSizeLabel(total) + "（已获取部分）"
		}
	}
	views = []webui.HealthCheckView{main, responses, docker}
	if agyConfigured || metrics.AGYDataBytes != nil && *metrics.AGYDataBytes > 0 {
		v := newView("AGY 数据")
		if metrics.AGYDataBytes != nil {
			v.StorageBytes, v.StorageSizeKnown = *metrics.AGYDataBytes, true
			v.Status, v.StatusLabel, v.Metric = "healthy", "正常", fileSizeLabel(*metrics.AGYDataBytes)
			v.Message, v.CheckedAt = "AGY 数据目录 · 含会话、恢复索引及文件日志", checkedAt
		}
		views = append(views, v)
	}
	return s.appendCPRStorage(views, metrics, now)
}

const (
	cprPostgresStorage = "CPR PostgreSQL"
	cprRedisStorage    = "CPR Redis"
	cprRuntimeStorage  = "CPR 运行数据"
)

var cprStorageNames = []string{cprPostgresStorage, cprRedisStorage, cprRuntimeStorage}

func (s *Server) appendCPRStorage(views []webui.HealthCheckView, metrics hostLogMetrics, now time.Time) []webui.HealthCheckView {
	if s.Keys == nil || s.Keys.Relay == nil {
		return views
	}
	if !metrics.GeneratedAt.IsZero() {
		now = metrics.GeneratedAt
	}
	for i, group := range []struct {
		message string
		keys    []string
	}{
		{"数据库文件及 WAL", []string{"postgres"}},
		{"Redis 数据目录，含 RDB 和 AOF", []string{"redis"}},
		{"运行文件及日志", []string{"data", "logs", "app_log", "postgres_log", "redis_log"}},
	} {
		v := webui.HealthCheckView{Component: cprStorageNames[i], Status: "warning", StatusLabel: "待采集", Metric: "—", Message: "CPR 存储占用数据暂不可用", CheckedAt: s.formatTime(now)}
		var size int64
		complete := true
		for _, key := range group.keys {
			n := metrics.CPRBytes[key]
			if n == nil || *n < 0 || size > (1<<63-1)-*n {
				complete = false
				break
			}
			size += *n
		}
		if complete {
			v.StorageBytes, v.StorageSizeKnown = size, true
			v.Status, v.StatusLabel, v.Metric, v.Message = "healthy", "正常", fileSizeLabel(size), group.message
			if i == 2 {
				data := *metrics.CPRBytes["data"]
				v.Message = fmt.Sprintf("运行文件 %s · 应用及容器日志 %s", fileSizeLabel(data), fileSizeLabel(size-data))
			}
			switch metrics.CPRHealth[[]string{"postgres", "redis", "app"}[i]] {
			case "healthy":
				v.Message += " · 容器健康检查通过"
			case "stopped":
				v.Status, v.StatusLabel = "stopped", "已停用"
				if s.Keys.Relay.Active() {
					v.Status, v.StatusLabel = "error", "异常"
				}
				v.Message += " · 容器已停止"
			case "unhealthy":
				v.Status, v.StatusLabel = "error", "异常"
				v.Message += " · 容器健康检查失败"
			default:
				v.Status, v.StatusLabel = "warning", "待检查"
				v.Message += " · 暂无容器健康结果"
			}
		}
		views = append(views, v)
	}
	return views
}
