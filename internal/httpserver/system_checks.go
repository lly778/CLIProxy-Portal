package httpserver

import (
	"strings"

	"cliproxy-portal/internal/webui"
)

// The two check buttons update only their own section. Results from the other
// section remain visible with their original checked-at time.
type systemCheckSnapshot struct {
	storage      []webui.HealthCheckView
	checks       []webui.HealthCheckView
	storageReady bool
	healthReady  bool
	retrying     bool
}

func (s *Server) mergeSystemChecks(next systemCheckSnapshot) systemCheckSnapshot {
	s.systemMu.Lock()
	defer s.systemMu.Unlock()
	if next.storageReady {
		s.systemChecks.storage = append([]webui.HealthCheckView(nil), next.storage...)
		s.systemChecks.storageReady = true
	}
	if next.healthReady {
		s.systemChecks.checks = append([]webui.HealthCheckView(nil), next.checks...)
		s.systemChecks.healthReady = true
		s.systemChecks.retrying = next.retrying
	}
	result := s.systemChecks
	result.storage = append([]webui.HealthCheckView(nil), result.storage...)
	result.checks = append([]webui.HealthCheckView(nil), result.checks...)
	return result
}

func uncheckedSystemViews(names ...string) []webui.HealthCheckView {
	views := make([]webui.HealthCheckView, 0, len(names))
	for _, name := range names {
		views = append(views, webui.HealthCheckView{
			Component: name, Status: "warning", StatusLabel: "未检查",
			Metric: "—", Message: "尚未检查", CheckedAt: "—",
		})
	}
	return views
}

// Each raw check belongs to exactly one total. Keep the original snapshot
// intact so a health-only refresh can reuse the individual measurements.
func compactStorageViews(items []webui.HealthCheckView) ([]webui.HealthCheckView, *webui.StorageBreakdown) {
	var cards, databases, otherItems []webui.HealthCheckView
	hasAGY := false
	for _, item := range items {
		switch item.Component {
		case "门户 SQLite", "CPAMP SQLite":
			cards = append(cards, item)
		case cprPostgresStorage, cprRedisStorage:
			databases = append(databases, item)
		default:
			hasAGY = hasAGY || item.Component == "AGY 数据"
			otherItems = append(otherItems, item)
		}
	}
	if len(databases) > 0 {
		db := storageTotal("CPR 数据库", databases)
		var parts []string
		for _, item := range databases {
			part := strings.TrimPrefix(item.Component, "CPR ") + " " + item.Metric
			if item.Status != "healthy" {
				part += "（" + item.StatusLabel + "）"
			}
			parts = append(parts, part)
		}
		db.Message = strings.Join(parts, " · ")
		cards = append(cards, db)
	}
	if len(otherItems) == 0 {
		return cards, nil
	}
	other := storageTotal("其他存储", otherItems)
	if len(databases) > 0 {
		return cards, &webui.StorageBreakdown{HealthCheckView: other, Items: otherItems}
	}
	// Without CPR the existing third card still fits in the database row.
	other.Message = "交互记录、CPA 与容器日志合计"
	if !other.StorageSizeKnown {
		other.Message = "交互记录及日志占用暂未全部获取"
	}
	if hasAGY {
		if other.StorageSizeKnown {
			other.Message = "交互记录、AGY 数据与日志文件合计"
		} else {
			other.Message = "交互记录、AGY 数据及日志占用暂未全部获取"
		}
	}
	return append(cards, other), nil
}

// Sum bytes before rounding. An incomplete sample must never look like a
// complete measurement, even when the known components are healthy.
func storageTotal(name string, items []webui.HealthCheckView) webui.HealthCheckView {
	v := webui.HealthCheckView{Component: name, Status: "healthy", StatusLabel: "正常", Metric: "—"}
	complete := len(items) > 0
	allStopped := len(items) > 0
	var total int64
	for _, item := range items {
		allStopped = allStopped && item.Status == "stopped"
		if item.CheckedAt != "" && (v.CheckedAt == "" || item.CheckedAt < v.CheckedAt) {
			v.CheckedAt = item.CheckedAt
		}
		if item.Status == "error" {
			v.Status, v.StatusLabel = "error", "异常"
		} else if item.Status != "healthy" && item.Status != "stopped" && v.Status != "error" {
			v.Status, v.StatusLabel = "warning", "需关注"
		}
		if !item.StorageSizeKnown || item.StorageBytes < 0 || total > (1<<63-1)-item.StorageBytes {
			complete = false
			continue
		}
		total += item.StorageBytes
	}
	if complete {
		v.StorageBytes, v.StorageSizeKnown, v.Metric = total, true, fileSizeLabel(total)
		if allStopped {
			v.Status, v.StatusLabel = "stopped", "已停用"
		}
	} else if v.Status == "healthy" {
		v.Status, v.StatusLabel = "warning", "需关注"
	}
	return v
}
