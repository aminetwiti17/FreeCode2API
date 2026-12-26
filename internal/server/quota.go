package server

import (
	"context"
	"net/http"
	"strings"
	"time"
)

// 账号额度与模型凭证（Ergo）两个管理接口：
//
//	GET  /api/accounts/{id}/usage          → 上游 /api/workspace/usage + 模型凭证状态
//	POST /api/accounts/{id}/claim-voucher  → 领当日模型凭证（ergo 的日额度）

const quotaTimeout = 25 * time.Second

// handleAccountUsage 是 GET /api/accounts/{id}/usage。
func (s *Server) handleAccountUsage(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 GET", "invalid_request_error")
		return
	}
	acct, ok := s.Store.Account(id)
	if !ok {
		writeOpenAIErr(w, http.StatusNotFound, "账号不存在", "not_found")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), quotaTimeout)
	defer cancel()
	cred := acct.Credential()
	out := map[string]any{"accountId": id}
	usage, uerr := s.Client.Usage(ctx, cred)
	if uerr != nil {
		out["usageError"] = uerr.Error()
	} else {
		out["usage"] = usage
	}
	catalog, cerr := s.Client.FetchCatalog(ctx, cred)
	if cerr != nil {
		out["catalogError"] = cerr.Error()
	} else {
		out["ergoVoucher"] = catalog.ErgoVoucher
		out["models"] = catalog.Models
	}
	writeJSON(w, http.StatusOK, out)
}

// handleAccountClaimVoucher 是 POST /api/accounts/{id}/claim-voucher（领 ergo 当日凭证）。
func (s *Server) handleAccountClaimVoucher(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 POST", "invalid_request_error")
		return
	}
	acct, ok := s.Store.Account(id)
	if !ok {
		writeOpenAIErr(w, http.StatusNotFound, "账号不存在", "not_found")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), quotaTimeout)
	defer cancel()
	cred := acct.Credential()
	catalog, err := s.Client.FetchCatalog(ctx, cred)
	if err != nil {
		writeOpenAIErr(w, http.StatusBadGateway, "拉模型目录失败："+err.Error(), "upstream_error")
		return
	}
	if catalog.ErgoVoucher == nil {
		writeJSON(w, http.StatusOK, map[string]any{"claimed": false, "message": "上游目录未提供模型凭证"})
		return
	}
	if catalog.ErgoVoucher.ActiveVoucher != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"claimed": false, "message": "今天已领过", "ergoVoucher": catalog.ErgoVoucher,
		})
		return
	}
	if strings.TrimSpace(catalog.ErgoVoucher.NextClaimableVoucherID) == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"claimed": false, "message": "当前没有可领的凭证", "ergoVoucher": catalog.ErgoVoucher,
		})
		return
	}
	res, err := s.Client.ClaimVoucher(ctx, cred, catalog.ErgoVoucher.NextClaimableVoucherID)
	if err != nil {
		writeOpenAIErr(w, http.StatusBadGateway, "领取凭证失败："+err.Error(), "upstream_error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"claimed": true, "voucherId": catalog.ErgoVoucher.NextClaimableVoucherID, "result": res,
	})
}
