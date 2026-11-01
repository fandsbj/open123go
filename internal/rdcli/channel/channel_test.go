// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package channel

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

// memEnd 一对互相连通的候选地址交换端（内存实现，模拟信令 hbbs）。
type memEnd struct {
	send chan []net.UDPAddr
	recv chan []net.UDPAddr
}

func newMemPair() (*memEnd, *memEnd) {
	c1 := make(chan []net.UDPAddr, 1)
	c2 := make(chan []net.UDPAddr, 1)
	return &memEnd{send: c1, recv: c2}, &memEnd{send: c2, recv: c1}
}

func (e *memEnd) Publish(mine []net.UDPAddr) ([]net.UDPAddr, bool, error) {
	select {
	case e.send <- mine:
	case <-time.After(3 * time.Second):
		return nil, false, errors.New("对端未参与交换")
	}
	select {
	case p := <-e.recv:
		return p, true, nil
	case <-time.After(3 * time.Second):
		return nil, false, errors.New("对端未参与交换")
	}
}

type failEx struct{}

func (failEx) Publish([]net.UDPAddr) ([]net.UDPAddr, bool, error) {
	return nil, false, errors.New("信令不支持候选交换")
}

// relayConn 中继链路的替身（只用来确认"回落到了中继"）。
type relayConn struct{ net.Conn }

// TestDialFallbackToRelay 打洞不通时必须自动走中继，并且把原因说清楚。
//
// 这是本包存在的全部意义：用户不关心 ICE/STUN，只关心"连上了"以及
// "为什么这次没走直连"。
func TestDialFallbackToRelay(t *testing.T) {
	called := false
	p := Params{
		Token:     "RD-1",
		RelayAddr: "relay.example.com:18443",
		Exchange:  failEx{},
		DialRelay: func(ctx context.Context, token string) (net.Conn, error) {
			called = true
			if token != "RD-1" {
				t.Fatalf("token 未透传: %q", token)
			}
			return &relayConn{}, nil
		},
	}
	res, err := Dial(context.Background(), p)
	if err != nil {
		t.Fatalf("打洞失败应回落中继而不是报错: %v", err)
	}
	if !called {
		t.Fatal("回落时应当真的去连中继")
	}
	if res.Kind != KindRelay {
		t.Fatalf("应为中继，实际 %s", res.Kind)
	}
	if !strings.Contains(res.Reason, "打洞失败") || !strings.Contains(res.Reason, "中继") {
		t.Fatalf("原因应说明打洞失败并已改中继，实际: %s", res.Reason)
	}
	if KindRelay.Good() {
		t.Fatal("中继不应被判为更优通道")
	}
}

// TestDialP2PPreferred 两端都在线时应优先拿到 P2P 直连。
func TestDialP2PPreferred(t *testing.T) {
	a, b := newMemPair()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	mk := func(ex *memEnd) Params {
		return Params{
			Token:      "RD-2",
			RelayAddr:  "relay.example.com:18443",
			Exchange:   ex,
			P2PTimeout: 6 * time.Second,
			DialRelay: func(ctx context.Context, token string) (net.Conn, error) {
				return &relayConn{}, nil
			},
		}
	}
	type out struct {
		r   *Result
		err error
	}
	ca := make(chan out, 1)
	cb := make(chan out, 1)
	go func() { r, err := Dial(ctx, mk(a)); ca <- out{r, err} }()
	go func() { r, err := Dial(ctx, mk(b)); cb <- out{r, err} }()

	ra := <-ca
	rb := <-cb
	if ra.err != nil || rb.err != nil {
		t.Fatalf("两端都在线应打洞成功: A=%v B=%v", ra.err, rb.err)
	}
	if ra.r.Kind != KindP2P || rb.r.Kind != KindP2P {
		t.Fatalf("应优先 P2P，实际 A=%s B=%s", ra.r.Kind, rb.r.Kind)
	}
	if !KindP2P.Good() || KindP2P.Label() != "P2P 直连" {
		t.Fatal("P2P 应判为更优通道且中文名正确")
	}
	_ = ra.r.Conn.Close()
	_ = rb.r.Conn.Close()
}

// TestDialNoP2PNoRelay 既不能打洞又没配中继时必须报错（不能返回一个假链路）。
func TestDialNoP2PNoRelay(t *testing.T) {
	p := Params{Token: "x", Exchange: failEx{}}
	if _, err := Dial(context.Background(), p); err == nil {
		t.Fatal("无中继时应返回错误")
	}
}

// TestBrief 把吓人的底层错误压成人能看懂的一句。
func TestBrief(t *testing.T) {
	cases := map[string]string{
		"P2P 探通超时: context deadline exceeded": "对称型 NAT",
		"候选地址交换超时（对端可能未参与打洞）":                 "对端未参与",
		"未获取到对端候选地址":                          "对端未参与",
	}
	for in, want := range cases {
		if got := brief(errors.New(in)); !strings.Contains(got, want) {
			t.Fatalf("brief(%q)=%q 应包含 %q", in, got, want)
		}
	}
}
