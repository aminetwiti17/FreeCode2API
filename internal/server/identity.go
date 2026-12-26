package server

import (
	"net/http"
	"strings"

	"freecode2api/internal/freecode"
	"freecode2api/internal/proxy"
	"freecode2api/internal/store"
)

// 账号身份档案（账号 × 出口 IP × 设备强绑定）在 server 层的规则：
//
//   - bindExit：换出口 = 换 epoch（新设备盐 + 新安装号），同一台"设备"不在被判死的
//     IP 上复活；
//   - 档案的 ExitKey / InstallID / DeviceSalt / Fingerprint 全池唯一（store 强制）；
//   - 启动时用档案重建指纹，与环境算出来的不一致就报漂移（不自动改，只告警）。

// bindExit 给账号换出口；有身份档案时同时换一代身份。
func (s *Server) bindExit(acct store.Account, entry, reason string) error {
	if entry == "" {
		return nil
	}
	if acct.Profile == nil {
		return s.Store.UpdateAccount(acct.ID, func(a *store.Account) bool {
			if a.Proxy == entry {
				return false
			}
			a.Proxy = entry
			return true
		})
	}
	next, err := acct.Profile.NextEpoch(proxy.EgressKey(entry), reason)
	if err != nil {
		return err
	}
	return s.Store.SetProfileAndProxy(acct.ID, next, &entry)
}

// rebindOffDeadExit 把绑在失败出口上的账号换到一条可用出口（返回是否换过）。
//
// 有身份档案时同时换一代身份（新盐 + 新安装号）：同一台“设备”不在被判死的 IP 上复活。
func (s *Server) rebindOffDeadExit(accountID string) bool {
	acct, ok := s.Store.Account(accountID)
	if !ok {
		return false
	}
	entry := s.proxies.pickReplacementExit(s.Store, accountID)
	if entry == "" {
		return false
	}
	if err := s.bindExit(acct, entry, freecode.ProfileReasonExitDead); err != nil {
		logServerError("换出口失败: " + err.Error())
		return false
	}
	return true
}

// rotateIdentity 给账号生成新一代身份（新盐 + 新安装号）；entry 非空时同时换出口。
func (s *Server) rotateIdentity(acct store.Account, entry, reason string) (*freecode.Profile, error) {
	if entry == "" {
		entry = acct.Proxy
	}
	if reason == "" {
		reason = freecode.ProfileReasonManual
	}
	// 没绑出口（空串）时档案的 ExitKey 也留空：出口唯一性只对真实出口生效。
	exitKey := ""
	if entry != "" {
		exitKey = proxy.EgressKey(entry)
	}
	var next *freecode.Profile
	var err error
	if acct.Profile != nil {
		next, err = acct.Profile.NextEpoch(exitKey, reason)
	} else {
		next, err = freecode.NewProfile(1, exitKey, reason)
	}
	if err != nil {
		return nil, err
	}
	// 新档案继承主机的平台/标签，保证同一台机上的设备画像自洽。
	if c := s.Client; c != nil {
		next.Platform, next.Arch, next.DeviceLabel, next.Timezone = c.Platform, c.Arch, c.DeviceLabel, c.Timezone
	}
	var proxyPtr *string
	if entry != "" {
		proxyPtr = &entry
	}
	if err := s.Store.SetProfileAndProxy(acct.ID, next, proxyPtr); err != nil {
		return nil, err
	}
	return next, nil
}

// identityDrift 用档案重建指纹，与档案里存的对不上就是环境漂移（内存/CPU/容器重建等）。
func (s *Server) identityDrift() map[string]string {
	out := map[string]string{}
	for _, a := range s.Store.Accounts() {
		if a.Profile == nil || a.Profile.Fingerprint == "" {
			continue
		}
		id, err := freecode.IdentityForProfile(a.Profile)
		if err != nil {
			out[a.ID] = "档案无法派生指纹：" + err.Error()
			continue
		}
		if id.Fingerprint != a.Profile.Fingerprint {
			out[a.ID] = "指纹与档案不一致（环境漂移）：档案 " + shortFingerprint(a.Profile.Fingerprint) + " ≠ 当前 " + shortFingerprint(id.Fingerprint)
		}
	}
	return out
}

func shortFingerprint(fp string) string {
	if len(fp) > 10 {
		return fp[:10] + "…"
	}
	return fp
}

// identityView 把身份档案转成控制台视图（不出盐与安装号全文）。
func identityView(a store.Account, drift map[string]string) map[string]any {
	view := map[string]any{"epoch": 0, "hasProfile": false}
	if a.Profile == nil {
		if msg := drift[a.ID]; msg != "" {
			view["drift"] = msg
		}
		return view
	}
	view["hasProfile"] = true
	view["epoch"] = a.Profile.Epoch
	view["fingerprint"] = shortFingerprint(a.Profile.Fingerprint)
	view["installId"] = shortFingerprint(a.Profile.InstallID)
	view["exitKey"] = a.Profile.ExitKey
	view["reason"] = a.Profile.Reason
	view["epochs"] = len(a.ProfileHistory) + 1
	if msg := drift[a.ID]; msg != "" {
		view["drift"] = msg
	}
	return view
}

// handleIdentityRotate 是 POST /api/accounts/{id}/rotate-identity。
func (s *Server) handleIdentityRotate(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 POST", "invalid_request_error")
		return
	}
	acct, ok := s.Store.Account(id)
	if !ok {
		writeOpenAIErr(w, http.StatusNotFound, "账号不存在", "not_found")
		return
	}
	var body struct {
		Proxy  string `json:"proxy"`
		Reason string `json:"reason"`
	}
	_ = jsonDecodeBody(r, &body)
	entry := strings.TrimSpace(body.Proxy)
	if entry != "" {
		if _, err := proxy.Parse(entry); err != nil {
			writeOpenAIErr(w, http.StatusBadRequest, "代理串非法："+err.Error(), "invalid_request_error")
			return
		}
	}
	next, err := s.rotateIdentity(acct, entry, strings.TrimSpace(body.Reason))
	if err != nil {
		writeOpenAIErr(w, http.StatusConflict, err.Error(), "identity_conflict")
		return
	}
	s.proxies.prune(s.Store.Accounts())
	writeJSON(w, http.StatusOK, map[string]any{
		"accountId":   id,
		"epoch":       next.Epoch,
		"fingerprint": shortFingerprint(next.Fingerprint),
		"installId":   shortFingerprint(next.InstallID),
		"exitKey":     next.ExitKey,
		"reason":      next.Reason,
	})
}
