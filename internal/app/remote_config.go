// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"open123go/internal/config"
	"open123go/internal/rdcli/signal"
)

// 远程协助（rdcli）信令/中继地址的读写。
//
// 之所以专门开一组端点，是因为 rdcli.signal_url 为空时界面只能显示
// 「未连接（未配置信令地址）」——用户在 GUI 里没有任何地方能改，
// 只能手工去 ~/.123go/config.json 里写 JSON 再重启。这里把配置暴露给
// 「远程协助」页，可就地填写、测试连通性并保存（保存即落盘、下次会话生效）。

// invalidConfig 构造一个「参数非法」类错误，交给 httpError 返回 400。
func invalidConfig(msg string) error { return errors.New(msg) }

// handleRemoteConfigGet GET /api/remote/config → 当前 rdcli 配置与官方缺省值。
func (a *App) handleRemoteConfigGet(w http.ResponseWriter, r *http.Request) {
	a.profilesMu.Lock()
	rc := a.cfg.Rdcli
	a.profilesMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"signal_url": rc.SignalURL,
		"relay_url":  rc.RelayURL,
		"transport":  rc.Transport,
		"stun":       rc.Stun,
		// 口令/凭据只回显「是否已设置」，绝不回明文；留空提交表示保持不变
		"has_auth":       maskSecret(rc.Auth),
		"has_auth_token": maskSecret(rc.AuthToken),
		// auth_source 让界面能说清"现在靠什么鉴权"，而不是笼统一句"已配置"
		"auth_source": a.rdcliAuthSource(),
		"device_id":   rc.DeviceID,
		// 官方缺省（前端「恢复默认」按钮用，也便于用户对照）
		"default_signal_url": config.DefaultSignalURL,
		"default_relay_url":  config.DefaultRdcliRelayURL,
		"config_path":        config.Path(),
	})
}

// handleRemoteConfigPost POST /api/remote/config → 局部更新 rdcli 配置并落盘。
// 请求体字段均可选（未提供即保持不变）：
//
//	{"signal_url":"https://relay.example.com"}  信令基址（可省 scheme，按 http:// 补全）
//	{"relay_url":"relay.example.com:18443"}     中继地址 host:port
//	{"auth":"共享口令"}                          共享口令（落盘加密；空串表示清除）
//	{"auth_token":"c1.xxx.yyy"}                 设备凭据（落盘加密；空串表示清除，回落共享口令）
//	{"transport":"tcp|quic|kcp"}                中继传输
//	{"stun":["stun:stun.l.google.com:19302"]}   STUN 服务器
//
// 正常路径是点「用注册码激活」（POST /api/remote/enroll）自动拿到 auth_token；
// 这里保留手填入口，是为了离线场景：管理员在 A 机激活后可以把凭据串抄到 B 机，
// 或者用配置管理工具直接下发。
func (a *App) handleRemoteConfigPost(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SignalURL *string   `json:"signal_url"`
		RelayURL  *string   `json:"relay_url"`
		Auth      *string   `json:"auth"`
		AuthToken *string   `json:"auth_token"`
		Transport *string   `json:"transport"`
		Stun      *[]string `json:"stun"`
	}
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.SignalURL == nil && body.RelayURL == nil && body.Auth == nil &&
		body.AuthToken == nil && body.Transport == nil && body.Stun == nil {
		httpError(w, http.StatusBadRequest, "请求体未包含可更新的设置项（signal_url / relay_url / auth / auth_token / transport / stun）")
		return
	}

	var (
		signalURL, relayURL, transport string
	)
	if body.SignalURL != nil {
		v, err := normalizeSignalURL(*body.SignalURL)
		if err != nil {
			httpError(w, http.StatusBadRequest, err.Error())
			return
		}
		signalURL = v
	}
	if body.RelayURL != nil {
		v, err := normalizeRelayAddr(*body.RelayURL)
		if err != nil {
			httpError(w, http.StatusBadRequest, err.Error())
			return
		}
		relayURL = v
	}
	if body.Transport != nil {
		v, err := normalizeTransport(*body.Transport)
		if err != nil {
			httpError(w, http.StatusBadRequest, err.Error())
			return
		}
		transport = v
	}

	a.profilesMu.Lock()
	if body.SignalURL != nil {
		if signalURL == "" {
			signalURL = config.DefaultSignalURL // 空串 = 恢复默认
		}
		a.cfg.Rdcli.SignalURL = signalURL
	}
	if body.RelayURL != nil {
		a.cfg.Rdcli.RelayURL = relayURL
	}
	if body.Auth != nil {
		a.cfg.Rdcli.Auth = strings.TrimSpace(*body.Auth)
	}
	if body.AuthToken != nil {
		// 手填凭据时做一次形态校验：写错的凭据串会在开会话时才 401，
		// 而这里能立刻告诉用户"这看起来不是凭据"。
		v := strings.TrimSpace(*body.AuthToken)
		if v != "" && !strings.HasPrefix(v, signal.CredPrefix) {
			a.profilesMu.Unlock()
			httpError(w, http.StatusBadRequest,
				"设备凭据应以 "+signal.CredPrefix+" 开头（形如 "+signal.CredPrefix+"<id>.<secret>）；"+
					"共享口令请填在「共享口令」一栏")
			return
		}
		a.cfg.Rdcli.AuthToken = v
	}
	if body.Transport != nil {
		a.cfg.Rdcli.Transport = transport
	}
	if body.Stun != nil {
		a.cfg.Rdcli.Stun = normalizeStun(*body.Stun)
	}
	rc := a.cfg.Rdcli
	err := a.cfg.Save()
	a.profilesMu.Unlock()
	if err != nil {
		httpError(w, http.StatusInternalServerError, "保存配置失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"signal_url": rc.SignalURL,
		"relay_url":  rc.RelayURL,
		"transport":  rc.Transport,
		"stun":       rc.Stun,
		"has_auth":   maskSecret(rc.Auth),
		// 凭据是否已设置 + 现在实际用哪个，UI 据此显示「设备凭据 / 共享口令」
		"has_auth_token": maskSecret(rc.AuthToken),
		"auth_source":    a.rdcliAuthSource(),
		// 信令客户端在「开始共享 / 连接」时构造，因此改动对正在进行的会话不生效
		"hint": "已保存，下次开始共享或连接时生效",
	})
}

// normalizeSignalURL 规范化信令基址：
//   - 缺 scheme 自动补 http://（如 relay.example.com/relay → http://relay.example.com/relay）；
//   - 去掉末尾斜杠（避免拼出 //api/verify）；
//   - 允许带路径前缀（云主机 443 复用时 nginx location /relay/ 反代的场景）；
//   - 空值合法（清空＝恢复默认，Load 时回落 DefaultSignalURL）。
func normalizeSignalURL(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "", invalidConfig("信令地址格式不正确: " + s)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", invalidConfig("信令地址只支持 http/https（中继裸端口才用 host:port）: " + s)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", invalidConfig("信令地址不要带查询串（?y=1）或片段（#y）: " + s)
	}
	// 路径段校验：允许前缀（/relay），但拒绝空段（//）与相对段（..）
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		if seg == ".." {
			return "", invalidConfig("信令地址路径不允许相对段（..）: " + s)
		}
	}
	if strings.Contains(u.Path, "//") {
		return "", invalidConfig("信令地址路径不允许空段（//）: " + s)
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == ".." {
			return "", invalidConfig("信令地址路径不允许相对段（..）: " + s)
		}
	}
	return strings.TrimRight(s, "/"), nil
}

// normalizeRelayAddr 规范化中继地址：空值回落官方缺省；必须是 host:port。
func normalizeRelayAddr(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return config.DefaultRdcliRelayURL, nil
	}
	if strings.Contains(s, "://") {
		return "", invalidConfig("中继地址只填 host:port，不要带 scheme: " + s)
	}
	host, portStr, ok := strings.Cut(s, ":")
	if !ok || host == "" {
		return "", invalidConfig("中继地址必须是 host:port，例如 relay.example.com:18443")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", invalidConfig("中继端口非法: " + portStr)
	}
	return host + ":" + portStr, nil
}

// normalizeTransport 校验中继传输方式（空值取 tcp）。
func normalizeTransport(s string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "tcp":
		return "tcp", nil
	case "quic":
		return "quic", nil
	case "kcp":
		return "kcp", nil
	default:
		return "", invalidConfig("不支持的传输方式（tcp / quic / kcp）: " + s)
	}
}

// normalizeStun 去掉空项与重复项，保持用户书写顺序。
func normalizeStun(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// maskSecret 口令的只读回显：已设置返回 true（附长度），未设置返回 false。
// 绝不回显明文——配置接口是 GET，明文口令会随手写进浏览器历史/日志。
func maskSecret(s string) map[string]any {
	if s == "" {
		return map[string]any{"set": false}
	}
	return map[string]any{"set": true, "len": len(s)}
}
