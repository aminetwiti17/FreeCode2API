package server

import (
	"net/http"
	"sort"
	"time"
)

// statsView 是 /api/stats 的响应：控制台「用量」面板用。
type statsView struct {
	Since     int64          `json:"since"`
	UptimeSec int64          `json:"uptime"`
	Totals    map[string]any `json:"totals"`
	ByModel   []statRow      `json:"byModel"`
	ByAccount []statRow      `json:"byAccount"`
	ByKey     []statRow      `json:"byKey"`
	ByPath    []statRow      `json:"byPath"`
	Hourly    []hourBucket   `json:"hourly"`
	// ErgoFallbacks 是各账号 free 日额度用尽后改用 ergo 的次数。
	ErgoFallbacks []fallbackRow `json:"ergoFallbacks"`
}

// fallbackRow 是一个账号的 ergo 回退次数。
type fallbackRow struct {
	Account string `json:"account"`
	Count   int64  `json:"count"`
}

type statRow struct {
	Key string `json:"key"`
	usageStat
	AvgDurationMs int64 `json:"avgDurationMs"`
}

// handleStats 是 GET /api/stats。
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 GET", "invalid_request_error")
		return
	}
	writeJSON(w, http.StatusOK, s.metrics.statsView(s.startAt))
}

func (m *metrics) statsView(startAt time.Time) statsView {
	m.mu.Lock()
	defer m.mu.Unlock()
	avgMs := int64(0)
	if m.totalReq > 0 {
		avgMs = m.totalDuration / m.totalReq
	}
	view := statsView{
		Since:     startAt.Unix(),
		UptimeSec: int64(time.Since(startAt).Seconds()),
		Totals: map[string]any{
			"requests":         m.totalReq,
			"errors":           m.totalErr,
			"promptTokens":     m.totalIn,
			"completionTokens": m.totalOut,
			"totalTokens":      m.totalIn + m.totalOut,
			"avgDurationMs":    avgMs,
		},
		ByModel:   rowsOf(m.byModel),
		ByAccount: rowsOf(m.acctDetail),
		ByKey:     rowsOf(m.byKey),
		ByPath:    rowsOf(m.byPath),
	}
	for account, count := range m.ergoFallbacks {
		view.ErgoFallbacks = append(view.ErgoFallbacks, fallbackRow{Account: account, Count: count})
	}
	sort.Slice(view.ErgoFallbacks, func(i, j int) bool { return view.ErgoFallbacks[i].Count > view.ErgoFallbacks[j].Count })
	// 24 小时分桶：按时间倒序（最近的在前），缺失的小时补 0 由前端处理。
	for _, b := range m.hourly {
		if b == nil {
			continue
		}
		view.Hourly = append(view.Hourly, *b)
	}
	sort.Slice(view.Hourly, func(i, j int) bool { return view.Hourly[i].Hour < view.Hourly[j].Hour })
	return view
}

func rowsOf(m map[string]*usageStat) []statRow {
	out := make([]statRow, 0, len(m))
	for k, st := range m {
		row := statRow{Key: k, usageStat: *st}
		if st.Requests > 0 {
			row.AvgDurationMs = st.DurationMs / st.Requests
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		return out[i].Key < out[j].Key
	})
	return out
}
