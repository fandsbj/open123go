// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package authtoken 提供 123go 账户令牌的签发与校验，作为「账户服务端（123go-server）」
// 与「远程协助中继（123go-relay）」之间唯一的令牌算法来源，避免两份实现漂移导致
// "账户登录了却连不上中继" 这类打通失败。
//
// 令牌为无状态 HMAC 签名串：<userID>|<expUnix>|<mac>
// 其中 mac = HMAC-SHA256(secret, userID|expUnix)。
// 校验时重算 mac 并比对，再检查过期，无需服务端存储会话——中继侧可纯本地验证，
// 不必每次回调账户服务端（避免循环依赖）。
//
// 关键约定：relay 与 server 必须配置同一个 jwt_secret，relay 才能认出 server 签发的令牌。
package authtoken

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// SignToken 签发令牌。
func SignToken(secret, userID string, ttl time.Duration) (string, error) {
	if userID == "" {
		return "", fmt.Errorf("userID 不能为空")
	}
	exp := time.Now().Add(ttl).Unix()
	payload := userID + "|" + strconv.FormatInt(exp, 10)
	mac := hmacHex(secret, payload)
	return payload + "|" + mac, nil
}

// VerifyToken 校验令牌，返回用户 ID；失败返回错误。
func VerifyToken(secret, token string) (string, error) {
	parts := strings.Split(token, "|")
	if len(parts) != 3 {
		return "", fmt.Errorf("令牌格式非法")
	}
	userID, expStr, mac := parts[0], parts[1], parts[2]
	payload := userID + "|" + expStr
	if !hmac.Equal([]byte(mac), []byte(hmacHex(secret, payload))) {
		return "", fmt.Errorf("令牌签名无效")
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil {
		return "", fmt.Errorf("令牌过期时间非法")
	}
	if time.Now().Unix() > exp {
		return "", fmt.Errorf("令牌已过期")
	}
	return userID, nil
}

// ParseBearer 从 Authorization 头提取令牌（支持 "Bearer <token>"）。
func ParseBearer(auth string) string {
	const prefix = "Bearer "
	if len(auth) > len(prefix) && strings.EqualFold(auth[:len(prefix)], prefix) {
		return strings.TrimSpace(auth[len(prefix):])
	}
	return strings.TrimSpace(auth)
}

func hmacHex(secret, msg string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(msg))
	return hex.EncodeToString(m.Sum(nil))
}
