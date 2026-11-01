// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package transport 传输层抽象（RustDesk 协议栈的“网络”层）。
//
// Link 是到对端（经 hbbr 中继或直接 P2P）的字节管道。本文件提供：
//   - tcpLink      （既有，基于 TCP）
//   - quicLink     （基于 quic-go 的 QUIC 流，低延迟、多路复用）
//   - kcpLink      （基于 xtaci/kcp-go 的 UDP 可靠传输，抗丢包）
//
// 三者都满足 net.Conn 接口，可无缝替换；上层只需关心 Seal(Envelope) 的收发。
//
// 另提供 GenerateSelfSigned 用于测试/自签名部署场景（生产请用正式证书 + TLS）。
package transport

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"time"
)

// GenerateSelfSigned 生成一张自签名证书（serverName 放入 SAN/DNS），用于测试或
// 内网自签名部署。生产环境应使用 CA 签发证书并开启 TLS。
func GenerateSelfSigned(serverName string) (tls.Certificate, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: serverName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * 365 * 10 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{serverName},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return tls.X509KeyPair(certPEM, keyPEM)
}

// ClientTLSInsecure 生成“跳过证书校验”的客户端 TLS 配置（仅用于自签名/内网测试）。
func ClientTLSInsecure(serverName string) *tls.Config {
	return &tls.Config{ServerName: serverName, InsecureSkipVerify: true, NextProtos: []string{"rdcli"}}
}

// ServerTLS 用给定证书构造服务端 TLS 配置（强制 TLS1.3）。
func ServerTLS(cert tls.Certificate) *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"rdcli"},
		MinVersion:   tls.VersionTLS13,
	}
}
