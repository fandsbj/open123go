// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

import (
	"net"
	"testing"
	"time"

	"open123go/internal/rdcli/channel"
	"open123go/internal/rdcli/codec"
)

// fakeLink 一条不做任何事的链路（只用来确认换的是不是同一条连接）。
type fakeLink struct{ net.Conn }

func TestLinkHolderSwapAndIsCurrent(t *testing.T) {
	a := &fakeLink{}
	b := &fakeLink{}
	h := newLinkHolder(a, channel.KindRelay, "先走中继")
	if h.get() != a {
		t.Fatal("初始链路不对")
	}
	old := h.swap(b, channel.KindP2P, "打洞成功")
	if old != a {
		t.Fatal("swap 应返回被替换掉的旧连接")
	}
	if h.isCurrent(a) {
		t.Fatal("旧连接不应再被当作当前链路")
	}
	if !h.isCurrent(b) {
		t.Fatal("新连接应是当前链路")
	}
	if k, why := h.info(); k != channel.KindP2P || why == "" {
		t.Fatalf("热升级后通道信息不对: %s / %s", k, why)
	}
}

// stubSignal 只实现候选交换的 Signal 替身。
type stubSignal struct {
	Signal
	peer string
	err  error
}

func (s *stubSignal) ExchangeCandidate(token string, addrs []string) ([]net.UDPAddr, error) {
	if s.err != nil {
		return nil, s.err
	}
	return []net.UDPAddr{{IP: net.ParseIP("203.0.113.7"), Port: 45678}}, nil
}

func TestCandidateVia(t *testing.T) {
	s := &stubSignal{}
	c := candidateVia{sig: s, token: "RD-X"}
	list, ok, err := c.Publish([]net.UDPAddr{{IP: net.ParseIP("10.0.0.1"), Port: 1234}})
	if err != nil || !ok {
		t.Fatalf("候选交换应成功: ok=%v err=%v", ok, err)
	}
	if len(list) != 1 || list[0].Port != 45678 {
		t.Fatalf("对端地址未取回: %+v", list)
	}
	s.err = errBoom
	if _, ok, _ := c.Publish(nil); ok {
		t.Fatal("信令报错时不应返回可用地址")
	}
}

var errBoom = &boomErr{}

type boomErr struct{}

func (*boomErr) Error() string { return "boom" }

func TestExchangeForDisabledWhenP2POff(t *testing.T) {
	cfg := &Config{}
	if exchangeFor(cfg, &stubSignal{}, "RD-X") != nil {
		t.Fatal("未开启 P2P 时不应构造候选交换（避免无谓的 UDP 尝试）")
	}
	cfg.P2P = true
	if exchangeFor(cfg, &stubSignal{}, "RD-X") == nil {
		t.Fatal("开启 P2P 后应能构造候选交换")
	}
}

// TestBitrateFor 画质档位 → 目标码率：必须单调且落在合理区间。
func TestBitrateFor(t *testing.T) {
	low := bitrateFor(RateState{Quality: codec.MinQuality, FPS: 20})
	high := bitrateFor(RateState{Quality: codec.MaxQuality, FPS: 20})
	if low >= high {
		t.Fatalf("画质越高码率应越大: %d vs %d", low, high)
	}
	if low < 100 || high > 8000 {
		t.Fatalf("码率区间不合理: %d..%d", low, high)
	}
}

// TestUpgradeDisabledWithoutExchange 未开启 P2P 时不启动升级循环（避免白耗端口）。
func TestUpgradeDisabledWithoutExchange(t *testing.T) {
	h := &HostSession{cfg: &Config{}, sig: &stubSignal{}, sessionID: "RD-Y"}
	if exchangeFor(h.cfg, h.sig, h.sessionID) != nil {
		t.Fatal("未开启 P2P 时不应有候选交换")
	}
	if h.punchBudget() <= 0 || h.punchBudget() > 30*time.Second {
		t.Fatalf("打洞预算不合理: %v", h.punchBudget())
	}
}
