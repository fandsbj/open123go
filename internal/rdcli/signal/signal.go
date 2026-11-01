// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package signal 实现 RustDesk hbbs 风格的信令服务器（ rendezvous ）。
//
// 职责：受助机建立「会话」、viewer 凭「机器码 + 会话 ID」配对、双方交换 NaCl 公钥
// 与 P2P 候选地址。本身不中转媒体数据，只负责“让两端在加密前互相认识并约好去哪个中继”。
//
// 身份模型（2026-09-27 重构，根除「会话码总是不变」）：
//   - 机器码（MachineCode）：由 identity 包派生，跨平台稳定，代表一台机器的长期身份。
//   - 会话 ID（SessionID）：每次协助临时随机（identity.NewSessionID），同时充当中继配对
//     令牌（relay token）。会话结束即作废，不可复用、不可预测。
//
// 配对流程：
//  1. host 向 CreateSession(machineCode, sessionID, pubkey) 登记本次会话。
//  2. viewer 向 Pair(machineCode, sessionID) 发请求 → 返回 {token=sessionID, relayAddr, hostPubKey}。
//  3. 两端各自 relay.Dial(relayAddr, token=sessionID)，中继把同 token 的两连接配对。
//  4. 之后所有流量由 crypto.Session 端到端加密。
package signal

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrMismatch 机器码与会话不匹配（操作员输入的受助机机器码，与信令侧登记的会话
// 所属机器码不一致）。这是「用户填错码」类硬失败，不可重试——必须明确告知用户
// 核对机器码与会话 ID，而不是笼统报「受控端可能已离线」或「已断开」。
var ErrMismatch = errors.New("机器码和会话不匹配")

// Peer 已注册设备（机器在线状态）。
type Peer struct {
	ID     string
	PubKey []byte // 仅在“机器级注册”场景用；会话级公钥走 Session.HostPub
}

// PairResult 配对结果（下发给 viewer）。
type PairResult struct {
	Token     string
	RelayAddr string
	Stun      []string // 建议的 STUN 服务器（P2P 打洞用）
	PubKey    []byte   // 对端（host）公钥
}

// Session 一次协助会话：受助机建立，viewer 凭「机器码 + 会话 ID」配对。
type Session struct {
	MachineCode string
	SessionID   string // 同时是给中继的配对 token
	HostPub     []byte // 受助机本轮临时 NaCl 公钥
	CreatedAt   time.Time
}

// Server hbbs 风格信令服务器（本期为单机内存版；分布式需共享存储）。
type Server struct {
	mu              sync.Mutex
	peers           map[string]*Peer               // machineCode -> 机器在线状态
	sessions        map[string]*Session            // sessionID(token) -> 会话
	machineSessions map[string]map[string]struct{} // machineCode -> 该机活跃会话集合
	relayAddr       string
	stun            []string
}

// New 创建信令服务器，relayAddr 为前端展示/下发的中继地址（如 "relay.example.com:8443"）。
func New(relayAddr string) *Server {
	return &Server{
		peers:           map[string]*Peer{},
		sessions:        map[string]*Session{},
		machineSessions: map[string]map[string]struct{}{},
		relayAddr:       relayAddr,
	}
}

// NewWithStun 同 New，但附带 STUN 服务器列表（供 P2P 打洞）。
func NewWithStun(relayAddr string, stun []string) *Server {
	s := New(relayAddr)
	s.stun = stun
	return s
}

// CreateSession 受助机建立一次协助会话：登记机器码 + 临时会话 ID + 本轮公钥。
//
// sessionID 同时作为中继配对令牌，因此必须不可预测（由 identity.NewSessionID
// 保证，6 位大写 hex / 24 bit 熵——中继拨号另带鉴权凭据，配对按机器码+会话 ID
// 二元组校验，会话码本身无需更长）。机器码用于把会话锚定到一台具体机器，并在
// Pair 时校验「你确实在连这台机器」，避免两台机器恰好生成相同 sessionID 时串台。
func (s *Server) CreateSession(machineCode, sessionID string, hostPub []byte) error {
	if machineCode == "" {
		return fmt.Errorf("机器码不能为空")
	}
	if sessionID == "" {
		return fmt.Errorf("会话 ID 不能为空")
	}
	if len(hostPub) != 32 {
		return fmt.Errorf("公钥长度必须为 32 字节")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ex, dup := s.sessions[sessionID]; dup {
		if ex.MachineCode != machineCode {
			return fmt.Errorf("会话 %s 已存在（被机器 %s 占用）", sessionID, ex.MachineCode)
		}
		// 同机重登记：固定会话 ID 下，上次共享若因进程被杀 / 断网 / 崩溃而没走
		// RevokeSession，旧条目会一直残留，把本次开始共享顶成 400「已存在」。
		// 信令条目按幂等刷新处理：换上本轮新公钥（每次启动都会重新生成密钥对）、
		// 续期时间，而不是拒绝。不同机器码占用同一 ID 仍然拒绝（防串台）。
		ex.HostPub = append([]byte(nil), hostPub...)
		ex.CreatedAt = time.Now()
		s.peers[machineCode] = &Peer{ID: machineCode} // 机器在线
		return nil
	}
	s.sessions[sessionID] = &Session{
		MachineCode: machineCode,
		SessionID:   sessionID,
		HostPub:     append([]byte(nil), hostPub...),
		CreatedAt:   time.Now(),
	}
	if s.machineSessions[machineCode] == nil {
		s.machineSessions[machineCode] = map[string]struct{}{}
	}
	s.machineSessions[machineCode][sessionID] = struct{}{}
	s.peers[machineCode] = &Peer{ID: machineCode} // 机器在线
	return nil
}

// RevokeSession 受助机结束会话时撤销（清理状态，避免 token 被复用）。幂等。
func (s *Server) RevokeSession(machineCode, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	se, ok := s.sessions[sessionID]
	if !ok {
		return nil // 已撤销/本就不存在：幂等，不报错
	}
	if se.MachineCode != machineCode {
		// 直接以 ErrMismatch 为根：上层 errors.Is 即可识别「用户填错码」，
		// 给出可操作的「请核对机器码与会话 ID」，而非笼统的已离线提示。
		return fmt.Errorf("%w：撤销会话时机器码与登记不符", ErrMismatch)
	}
	delete(s.sessions, sessionID)
	if set := s.machineSessions[machineCode]; set != nil {
		delete(set, sessionID)
		if len(set) == 0 {
			delete(s.machineSessions, machineCode)
			delete(s.peers, machineCode)
		}
	}
	return nil
}

// Pair viewer 请求与 (machineCode, sessionID) 配对，返回中继 token 与 host 公钥。
func (s *Server) Pair(machineCode, sessionID string) (*PairResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	se, ok := s.sessions[sessionID]
	if !ok {
		return nil, fmt.Errorf("会话 %s 不存在或已结束", sessionID)
	}
	if se.MachineCode != machineCode {
		// 配对阶段的不匹配是用户填错码，必须带上 ErrMismatch 根让上层识别。
		return nil, fmt.Errorf("%w：机器码 %s 与该会话不匹配", ErrMismatch, machineCode)
	}
	return &PairResult{
		Token:     se.SessionID,
		RelayAddr: s.relayAddr,
		Stun:      s.stun,
		PubKey:    se.HostPub,
	}, nil
}

// HasSession 查询会话是否在线（供测试/探活）。
func (s *Server) HasSession(machineCode, sessionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	se, ok := s.sessions[sessionID]
	return ok && se.MachineCode == machineCode
}

// machineOfSession 反查会话对应的机器码（供配对频控按机器码维度计数）。
//
// keyexchange / candidate 请求体只带 token（=会话 ID），不带机器码，需经此反查
// 才能把该次配对动作计入「机器码」限流桶。会话不存在（如未建会话就直接打洞）
// 返回空串，此时仅走 IP 维度限流。
func (s *Server) machineOfSession(sessionID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if se, ok := s.sessions[sessionID]; ok {
		return se.MachineCode
	}
	return ""
}

// HasPeer 查询机器是否在线（任一活跃会话即视为在线）。
func (s *Server) HasPeer(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.peers[id]
	return ok
}

// Lookup 查询机器在线状态（保留，备用）。
func (s *Server) Lookup(id string) (*Peer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.peers[id]
	if !ok {
		return nil, fmt.Errorf("设备 %s 未上线", id)
	}
	return p, nil
}
