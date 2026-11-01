// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package p2p

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	kcp "github.com/xtaci/kcp-go/v5"
)

// 打洞与直连的默认时间参数。
const (
	// DefHoleTimeout 一次完整打洞尝试的预算（含 STUN、候选交换与双向探通验证）。
	// 10 秒：跨公网（不同 NAT）打洞的往返与 NAT 映射建立普遍在 1~3 秒内，
	// 但弱网/运营商级 CGNAT 下偶发 5 秒以上；6 秒预算会误杀本可成功的会话。
	DefHoleTimeout = 10 * time.Second
	// helloInterval 双向探通包的发送间隔。
	helloInterval = 200 * time.Millisecond
	// helloMagic 探通包内容。特意用非 KCP 形态的短串：KCP 自带 CRC 校验，
	// 这些包会被 ARQ 层当作坏包丢弃，不会污染数据通道。
	helloMagic = "RDCLI-P2P-HELLO"
	// p2pKeepaliveMagic 直连存活探活包内容。与 helloMagic 同理，对端 kcp-go 会因
	// CRC 校验失败直接丢弃（见 sess.go 的 packetInput），不会污染数据通道。
	// 它存在的意义不是走 KCP，而是**绕过 KCP 直接往打洞套接字写 UDP**：即便 KCP
	// 发送缓冲被瞬时单边丢包填满、sess.Write 阻塞，这条原始 UDP 仍持续往外发，
	// 从而不断刷新本机防火墙/NAT 对“对端→本机”回程的状态表项，避免其超时后把
	// 回程掐断（“P2P 通了十几秒又断、反复重连”的根因之一）。
	p2pKeepaliveMagic = "RDCLI-P2P-NOP"
	// p2pGoMagic / p2pGoAckMagic 切换确认的「带内」信号：直接走 P2P KCP 数据通道，
	// 不经中继。此前的 ack/confirm 全走中继——打洞握手已经证明直连双向可达，确认
	// 信号却绕道一条可能正在抖动的中继，一旦丢失，两端各自等超时后废弃这条刚验证
	// 可用的直连（线上 2026-10-07：双向探通成功、操作员 ack 已发，受助机却始终没
	// 进入确认分支，12s 后退回中继，P2P 永远切不上）。改为：操作员经直连发 GO，
	// 受助机读到后回 GO-ACK 并切链，操作员收到 GO-ACK 再切——确认与被确认都只
	// 依赖直连本身，中继信号保留作兜底，先到先生效。
	GoMagic    = "RDCLI-P2P-GO"    // 操作员→受助机：我这边通了，请确认切链
	GoAckMagic = "RDCLI-P2P-GOACK" // 受助机→操作员：我也切了，你切吧
)

// p2pKeepaliveInterval 直连存活探活的发送间隔。
//
// 必须远小于任何防火墙/NAT 的 UDP 状态表超时（常见 30s+，个别严苛环境低至数秒）。
// 取 2s：即便遭遇数秒的瞬时单边丢包，本机回程状态表也始终被刷新，不会塌缩成
// 单向不通；同时其发送不依赖 KCP 缓冲，故不会被链路抖动“饿死”。该值可被单测调小以加速验证。
var p2pKeepaliveInterval = 2 * time.Second

// ErrNoCandidate 没有拿到对端候选地址（对端未参与打洞）。
var ErrNoCandidate = errors.New("未获取到对端候选地址")

// ErrSameNAT 两端处于同一 NAT（共享公网出口 IP）。
//
// 受助机是宿主机的 NAT 虚拟机、操作员就是宿主机本身时，两端 STUN 反射出的公网 IP
// 完全相同。这种拓扑下"反射公网地址"打洞需要路由器 hairpin（基本不支持），大概率必败；
// 但两端**往往就在同一局域网甚至同一网段**（VMware NAT 虚拟机 192.168.75.140 与宿主机
// VMnet 192.168.75.1 同网段），私有地址经常能直接直连，比绕公网中继更快更稳。
//
// 因此 dial.Hole 在命中"同一 NAT"时**不会放弃 P2P**：候选按「同子网 → 跨子网私网 →
// 公网反射」排序逐个尝试——同子网直连最快，跨子网私网（同出口不同内网段，如操作员
// 172.23.144.1 与受助机 192.168.75.185）也值得一试（部分拓扑路由可达），公网反射
// 殿后。只有当**全部**候选都不可达时，才返回本错误，由调用方回落中继，且不再为本次
// 会话重试图 P2P（避免打断稳定的中继）。
var ErrSameNAT = errors.New("两端处于同一 NAT")

// DefaultStun 用户未配置 rdcli.stun 时使用的内置 STUN 服务器。
//
// 为什么要有默认值：P2P 打洞要靠 STUN 知道"自己在公网上的样子"。
// 不填 STUN 也能打洞，但发布的只是本机私网地址，跨公网基本必失败——
// 结果是所有会话都走中继，"自动选路"形同虚设。
//
// 排序按中国大陆可达性（实测 2026-09，本机仅第一项有响应），逐个尝试首个成功即可；
// 全部失败不致命：退化为本地地址，同内网/全锥 NAT 下仍可能直连。
var DefaultStun = []string{
	"stun.chat.bilibili.com:3478",
	"stun.miwifi.com:3478",
	"stun.l.google.com:19302",
}

// Options 一次 P2P 打洞的参数。
type Options struct {
	// Token 会话码/中继 token。两端用它派生同一个 KCP conv，
	// 保证 ARQ 会话能配对（KCP 靠 conv 区分会话）。
	Token string
	// Stun STUN 服务器列表（按顺序尝试，首个成功即可）。
	Stun []string
	// Exchange 候选地址交换通道（由信令 hbbs 提供）。
	Exchange CandidateExchange
	// Key KCP 对称口令（Salsa20）。可为空。
	Key []byte
	// Timeout 整次尝试的预算；0 取 DefHoleTimeout。
	Timeout time.Duration
	// Port 本地 UDP 套接字绑定的端口；0 表示由系统随机分配（默认、向后兼容）。
	//
	// 为什么需要它：P2P 打洞的"入站"方向（对端朝我们发的 HELLO 探通包）在 Windows
	// 上常被 Windows Defender 防火墙按"入站 UDP + 未知端口"默认丢弃。系统随机端口
	// 每次启动都变，根本无法做一条稳定的放行规则——于是出现"同一网段本该直连、有时能
	// 有时不能"的诡异现象（首次运行弹过防火墙允许、重装/重启后规则失效）。
	// 把它固定下来（配合 P2PTimeout/Firewall 放行），就能在受助机上建一条"按端口"的
	// 持久入站规则，宿主机↔虚拟机这类同网段直连再也不被拦。绑定失败（端口被占）时
	// Hole 自动回退到随机端口，不因此中断打洞。
	Port int
	// Logger 可选：打洞过程的关键节点回调（排障用，UI 可直接展示）。
	Logger func(string)
}

// Conn 一条经 UDP 打洞建立的 P2P 直连。
//
// 刻意**不是**裸 UDP：裸 UDP 有三个致命问题——
//  1. 无分片重组，单帧超过路径 MTU（公网上通常只有 1200 字节左右）直接发不出去；
//  2. 无重传，丢一个分片整帧就废掉，画面会碎；
//  3. 无顺序保证，帧头会被打乱。
//
// 因此在 UDP 之上叠一层 KCP（ARQ + 分片 + 保序），得到与 TCP 一样可靠的字节流，
// 但保留 UDP 打洞的可穿透性。这也让上层的 transport.WriteFrame/ReadFrame 无需改动。
type Conn struct {
	sess   *kcp.UDPSession
	pc     *net.UDPConn
	peer   net.Addr
	remote string
	done   chan struct{} // 关闭时关闭，停止探活 goroutine
	once   sync.Once
}

// Read 读数据；裸探通包不会到这里（KCP 层按坏包丢弃），
// 但 KCP 发送的握手 HELLO 可能残留在会话里，无条件丢弃——
// 数据帧是端到端密文，不可能与之撞形。
func (c *Conn) Read(b []byte) (int, error) {
	for {
		n, err := c.sess.Read(b)
		if err != nil {
			return n, err
		}
		if n >= len(helloMagic) && string(b[:len(helloMagic)]) == helloMagic {
			continue
		}
		return n, nil
	}
}

// NewConn 在一个已打通的 UDP 套接字上建立 KCP 会话。
//
// conv 由 token 派生：两端用同一个 token 才能得到相同 conv，KCP 才能配对。
// ownConn=false，关闭 Conn 不会连带关掉调用方的套接字（打洞套接字可能要复用）。
func NewConn(token string, pc *net.UDPConn, peer net.Addr) (*Conn, error) {
	block, err := kcp.NewSalsa20BlockCrypt(nil)
	if err != nil {
		return nil, err
	}
	conv := convFor(token)
	sess, err := kcp.NewConn3(conv, peer, block, 0, 0, pc)
	if err != nil {
		return nil, err
	}
	sess.SetStreamMode(true) // 字节流语义，分帧交给上层
	sess.SetNoDelay(1, 10, 2, 1)
	sess.SetWindowSize(512, 512)
	sess.SetMtu(1200) // 公网安全 MTU，超过会静默丢包
	c := &Conn{sess: sess, pc: pc, peer: peer, remote: peer.String(), done: make(chan struct{})}
	go c.keepalive()
	return c, nil
}

// outboundIP 探出本机"出网"用的那个 IP。
//
// 手法：UDP connect 到目标地址（不发任何包，只让内核做一次路由选择），
// 再读回 LocalAddr——这就是内核会选择的那条出网地址。
// 拿到它才能把 0.0.0.0 这种"未指定"地址替换成可回包的真实地址。
func outboundIP(hints []string) net.IP {
	targets := make([]string, 0, len(hints)+1)
	for _, s := range hints {
		if host, _, err := net.SplitHostPort(TrimScheme(s)); err == nil && host != "" {
			targets = append(targets, net.JoinHostPort(host, "3478"))
		}
	}
	targets = append(targets, "8.8.8.8:53", "127.0.0.1:53")
	for _, t := range targets {
		c, err := net.DialTimeout("udp", t, 300*time.Millisecond)
		if err != nil {
			continue
		}
		addr, ok := c.LocalAddr().(*net.UDPAddr)
		_ = c.Close()
		if ok && addr.IP != nil && !addr.IP.IsUnspecified() {
			return addr.IP
		}
	}
	return nil
}

// convFor 由 token 派生 KCP conv（两端一致）。
func convFor(token string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(token))
	return h.Sum32()
}

func (c *Conn) Write(b []byte) (int, error) { return c.sess.Write(b) }

// ReadKeep 读原始 KCP 字节流，不做 Conn.Read 的「HELLO 残留整块丢弃」。
// 仅供带内信号等待方（WaitMagic）使用——它需要看到全部字节并自行剔除残留，
// 否则与 HELLO 拼在同一读块里的信号会被一并丢弃。
func (c *Conn) ReadKeep(b []byte) (int, error) { return c.sess.Read(b) }

func (c *Conn) Close() error {
	// 先停探活 goroutine（ownConn=false 时 sess.Close 不会关底层 UDP 套接字，
	// 不显式停会让 goroutine 在已废弃的连接上继续空发）。
	c.once.Do(func() { close(c.done) })
	return c.sess.Close()
}

// keepalive 持续往打洞套接字发原始 UDP 探活包，刷新本机防火墙/NAT 的回程状态表，
// 让 P2P 直连在静默或瞬时单边丢包时也不因状态表超时塌缩成单向不通。详见
// p2pKeepaliveMagic 的注释。goroutine 在 Conn.Close 时随 done 关闭而退出。
func (c *Conn) keepalive() {
	tk := time.NewTicker(p2pKeepaliveInterval)
	defer tk.Stop()
	c.sendNoop()
	for {
		select {
		case <-c.done:
			return
		case <-tk.C:
			c.sendNoop()
		}
	}
}

func (c *Conn) sendNoop() {
	// NewConn 总是以 &peer（*net.UDPAddr）传入，故此处断言指针形态即可。
	addr, ok := c.peer.(*net.UDPAddr)
	if !ok {
		return
	}
	// 写失败（套接字已关/对端不可达）静默忽略：探活本就是尽力而为的保活，
	// 不应因单次失败而中断；done 关闭即整体退出。
	_, _ = c.pc.WriteToUDP([]byte(p2pKeepaliveMagic), addr)
}

// SendMagic 经直连发送带内信号（GO / GO-ACK）。KCP 的 ARQ 会重传到对端确认为止，
// 只要这条直连还活着信号就丢不了——这正是带内确认比走中继可靠的原因。
func (c *Conn) SendMagic(magic string) error {
	_, err := c.Write([]byte(magic))
	return err
}

// WaitMagic 在直连上等待对端的带内信号（GO / GO-ACK），收到返回 true，
// ctx 取消、读错误或流量异常返回 false。
//
// 必须读原始 KCP 字节流（ReadKeep）并自带「剔除握手残留」的扫描逻辑：
// 握手期双方各写了一串 HELLO，被读走的只有一个，其余残留在 KCP 流里且**先于**
// 本信号到达；Conn.Read 会把「以 HELLO 开头的整块」丢掉——若残留与 GO 拼在同一
// 读块里，整块丢弃会把 GO 一并丢掉。这里逐块累积、先剔 HELLO 再匹配魔数，
// 且魔数跨读块拼接也能命中。
func WaitMagic(ctx context.Context, c *Conn, magic string) bool {
	var pend []byte
	buf := make([]byte, 512)
	hello := []byte(helloMagic)
	want := []byte(magic)
	for {
		if err := ctx.Err(); err != nil {
			return false
		}
		// 短读超时轮询：保证能及时响应 ctx 取消（切链后由调用方 cancel）。
		if err := c.SetReadDeadline(time.Now().Add(500 * time.Millisecond)); err != nil {
			return false
		}
		n, err := c.ReadKeep(buf)
		if err != nil {
			select {
			case <-ctx.Done():
				return false
			default: // 纯超时，继续等
			}
			continue
		}
		pend = append(pend, buf[:n]...)
		for {
			if bytes.Contains(pend, want) {
				return true
			}
			if i := bytes.Index(pend, hello); i >= 0 {
				pend = pend[i+len(hello):] // 剔除握手残留的探通包字节
				continue
			}
			break
		}
		if len(pend) > 4096 { // 正常只会有几个 HELLO 残留，超出即视为流量异常
			return false
		}
	}
}
func (c *Conn) LocalAddr() net.Addr                { return c.sess.LocalAddr() }
func (c *Conn) RemoteAddr() net.Addr               { return c.sess.RemoteAddr() }
func (c *Conn) SetDeadline(t time.Time) error      { return c.sess.SetDeadline(t) }
func (c *Conn) SetReadDeadline(t time.Time) error  { return c.sess.SetReadDeadline(t) }
func (c *Conn) SetWriteDeadline(t time.Time) error { return c.sess.SetWriteDeadline(t) }

// Peer 返回对端的 UDP 地址（打洞目标），供日志与 UI 展示。
func (c *Conn) Peer() string { return c.remote }

// Hole 完成一次完整的 P2P 打洞，返回可直接当 net.Conn 用的直连。
//
// 流程（两端对称，不区分主从）：
//  1. 建本地 UDP 套接字（端口由系统分配）；
//  2. 经 STUN 拿到自己的 NAT 反射地址（全部失败则退化为本地地址，仍可能同内网直连）；
//  3. 经信令把反射地址交给对端，换回对端地址；
//  4. 双方互发探通包打开 NAT（这一步必须"往外发"，NAT 才会放行回程）；
//  5. 双向探通验证：收到对端的 HELLO 才算真通——只发不收会在对称 NAT 下
//     得到一条"看起来建好了、实际单向不通"的假直连，画面永远黑屏。
//
// 任一步失败都返回 error，调用方据此回落中继。
func Hole(ctx context.Context, opt Options) (*Conn, error) {
	if opt.Exchange == nil {
		return nil, errors.New("缺少候选地址交换通道")
	}
	budget := opt.Timeout
	if budget <= 0 {
		budget = DefHoleTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	if opt.Logger != nil {
		if opt.Port > 0 {
			opt.Logger(fmt.Sprintf("开始 P2P 打洞：建本地 UDP 套接字（绑定固定端口 %d，便于防火墙放行）", opt.Port))
		} else {
			opt.Logger("开始 P2P 打洞：建本地 UDP 套接字（系统随机端口）")
		}
	}

	// 绑定地址：指定 Port 时绑固定端口（便于受助机建持久防火墙规则）；
	// 否则系统随机分配。固定端口被占用则由 ListenUDP 报错、下面回退随机端口重试。
	bindAddr := &net.UDPAddr{Port: opt.Port}
	pc, err := net.ListenUDP("udp4", bindAddr)
	if err != nil {
		if opt.Port > 0 {
			// 固定端口被占用：回退随机端口，保证本次打洞仍能进行（仅牺牲"可固定放行"的便利性）。
			if opt.Logger != nil {
				opt.Logger(fmt.Sprintf("固定端口 %d 绑定失败（%v），回退系统随机端口继续打洞", opt.Port, err))
			}
			opt.Port = 0
			pc, err = net.ListenUDP("udp4", &net.UDPAddr{})
			if err != nil {
				return nil, fmt.Errorf("创建 UDP 套接字失败: %w", err)
			}
		} else {
			return nil, fmt.Errorf("创建 UDP 套接字失败: %w", err)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("创建 UDP 套接字失败: %w", err)
	}
	// 套接字必须绑 0.0.0.0（这样发往任何网卡的包都能被同一条连接收到），
	// 但**发布出去的地址不能是 0.0.0.0**：对端拿它没法发包，KCP 也会因为
	// 收到包的源地址与 remote 不符而把数据全部丢掉——表现为握手成功却一帧都传不动。
	my := *pc.LocalAddr().(*net.UDPAddr)
	if my.IP == nil || my.IP.IsUnspecified() {
		if ip := outboundIP(opt.Stun); ip != nil {
			my.IP = ip
		}
	}

	// 反射地址：STUN 只用于"知道自己在公网上的样子"，失败不致命
	// （同一内网/全锥 NAT 下用本地地址也可能通），故只记录不中断。
	//
	// 但要给这整段设一个总预算：内置/用户配置的服务器可能是不可达的，
	// 逐个等超时会把整次打洞预算吃得一干二净，后面的候选交换和探通就没时间了。
	stunBudget := 2500 * time.Millisecond
	if budget/2 < stunBudget {
		stunBudget = budget / 2
	}
	stunDeadline := time.Now().Add(stunBudget)
	gotReflexive := false
	for _, s := range opt.Stun {
		select {
		case <-runCtx.Done():
			_ = pc.Close()
			return nil, runCtx.Err()
		default:
		}
		if time.Now().After(stunDeadline) {
			if opt.Logger != nil {
				opt.Logger("STUN 探测超预算，退化为本地地址打洞")
			}
			break
		}
		addr, err := stunGetMapped(s, 1200*time.Millisecond)
		if err == nil && addr.IP != nil && addr.Port != 0 {
			my = addr
			gotReflexive = true
			if opt.Logger != nil {
				opt.Logger(fmt.Sprintf("STUN %s 反射地址 %s", s, addr.String()))
			}
			break
		}
	}

	// 本端候选列表：全部本地 IPv4 接口地址（统一用套接字端口）优先，
	// 反射公网地址（若有）殿后。
	//
	// 只发布一个地址是“打洞从未成功”的经典根因：NAT 模式虚拟机的反射地址与
	// 宿主机同属一个出口公网 IP，互发依赖路由器 hairpin（家用路由器基本不支持），
	// 而本来可直连的「宿主虚拟网卡 ↔ 虚拟机网段」本地路径从未被尝试过。
	// 多候选 + 逐候选探测把这类拓扑一网打尽：只要任意一对地址双向可达即成功。
	//
	// 关键约束（吃过 kcp-go 源地址锁定的亏）：KCP 会话一旦建立，kcp-go 的收包循环
	// 只接受“源地址 == 会话 remote”的数据包，源不一致的直接丢弃。所以**不能**同时
	// 向对端多个候选地址发探测再随机锁定其中一个当 remote——那样两端各自锁定的
	// “源/目标”对可能不对称（一端锁 loopback、另一端锁 LAN 网卡），数据通道必断。
	// 正确做法是逐候选尝试：一次只朝一个对端候选发探测、也只把它当 remote，
	// 源与目标天然对称。
	port := pc.LocalAddr().(*net.UDPAddr).Port
	ifaces := localCandidates(port)
	mine := dedupAddrs(append(ifaceUDPAddrs(ifaces), my)) // 本地优先，反射殿后
	localSubnets := ifaceSubnets(ifaces)                  // 本机各接口子网，用于把同子网对端候选排到最前

	// 候选交换：一端先到会阻塞等另一端，超时由信令侧控制。
	type candRes struct {
		peers []net.UDPAddr
		ok    bool
		err   error
	}
	candCh := make(chan candRes, 1)
	go func() {
		a, ok, err := opt.Exchange.Publish(mine)
		if err != nil && strings.Contains(err.Error(), "返回 400") {
			// 旧版 hbbs 把 Addr 当单个 "ip:port" 解析，收到分号分隔的多候选串会
			// 直接 400（此时服务端什么都没登记，重试是安全的）。退回只发反射
			// 地址——与旧版客户端行为一致，先保住"能交换"：不同出口的拓扑仍可
			// 打洞成功；同出口（NAT 模式虚拟机）则要等 hbbs 升级到多候选版本。
			if opt.Logger != nil {
				opt.Logger("服务端拒绝多候选（hbbs 版本过旧），退回单候选交换: " + err.Error())
			}
			single := my
			if single.IP == nil || single.Port == 0 {
				single = mine[0] // STUN 失败时退而取首个本地接口地址，保证发出去的是合法 "ip:port"
			}
			a, ok, err = opt.Exchange.Publish([]net.UDPAddr{single})
		}
		candCh <- candRes{a, ok, err}
	}()
	var peers []net.UDPAddr
	select {
	case r := <-candCh:
		if r.err != nil {
			_ = pc.Close()
			return nil, fmt.Errorf("候选地址交换失败: %w", r.err)
		}
		if !r.ok || len(r.peers) == 0 {
			_ = pc.Close()
			return nil, ErrNoCandidate
		}
		peers = dedupAddrs(r.peers)
	case <-runCtx.Done():
		_ = pc.Close()
		return nil, fmt.Errorf("候选地址交换超时（对端可能未参与打洞）: %w", runCtx.Err())
	}

	// NAT 拓扑判定（只影响候选**顺序与提示**，绝不放弃打洞）：
	//
	// 同一 NAT（本端反射公网 IP 与对端任一候选同 IP）：两端走同一个出口，典型如
	// 受助机是宿主机的 NAT 虚拟机、操作员就是宿主机本身，或两端同处一个内网。
	// 公网反射路径依赖 hairpin（基本不支持）大概率必败，但私有候选——同子网直连、
	// 乃至跨子网私网路由——都值得尝试。
	//
	// 不同 NAT（对端候选里含有与本端不同的公网地址）：这正是 UDP 打洞的标准场景，
	// **照常打洞**——双方互发探通包把各自的 NAT 打出回程口子，全锥/受限锥 NAT 下
	// 大概率可通；对称 NAT 打不通属预期，预算耗尽后由调用方回落中继。
	// （旧行为是"检测到不同 NAT 直接放弃打洞"，等于让最常见的跨公网场景永远走中继，
	// P2P 形同虚设——已移除。）
	sameNAT := gotReflexive && isPublicIP(my.IP) && peerHasIP(peers, my.IP)
	if sameNAT {
		if opt.Logger != nil {
			opt.Logger(fmt.Sprintf("检测到两端处于同一 NAT（公网 IP %s 相同）：同子网直连优先，"+
				"跨子网私网与公网反射候选依次尝试，全部失败才回落中继", my.IP.String()))
		}
	}
	if opt.Logger != nil {
		addrs := make([]string, 0, len(peers))
		for i := range peers {
			addrs = append(addrs, peers[i].String())
		}
		opt.Logger(fmt.Sprintf("拿到对端 %d 个候选地址（本机 %d 个）：%s",
			len(peers), len(mine), strings.Join(addrs, " ")))
	}

	// 候选排序：私网/回环地址优先，公网反射地址殿后。NAT 模式虚拟机最常见的
	// 「宿主虚拟网卡 ↔ 虚拟机网段」本地路径是私网地址，优先尝试能最快打通。
	mineSorted := sortAddrs(mine)
	peersSorted := sortAddrs(peers)

	// 主从角色：两端必须就“谁主动发起”达成一致，否则各自独立迭代候选会在多网卡
	// 机器上锁成不同的交叉对（KCP 源地址被 kcp-go 静默丢弃，握手必超时）；更糟的
	// 是还可能**双双判为被动方**、谁都不发探通包，打洞必然超时（实测 2026-10-06，
	// 本机 WSL 网卡 172.23.144.1 与 LAN 网卡 192.168.0.x 并存时旧比大小规则即触发）。
	//
	// 旧规则「本机首候选 vs 对端首候选比字符串大小」的锚点不对称：两侧比较的是
	// 不同的地址对，结果不保证互斥。现改为**对称锚点**：把双方候选合并成同一个
	// 并集并用与 sortAddrs 一致的确定性排序（私网/回环优先，同秩比字符串），
	// 并集里排最前的那个地址属于谁，谁就是主动方。两端算出的并集相同（候选交换
	// 是镜像的），因此结论必然一致且恰有一方主动。注意排序必须带秩：纯字符串
	// 排序会让公网反射地址（120.x < 172.x）抢走最小位，而它同时出现在双方
	// 列表里，两侧都判不出归属。极端平局退回旧规则兜底，端口不同必分胜负。
	union := sortAddrs(append(append([]net.UDPAddr(nil), mineSorted...), peersSorted...))
	initiator := union[0].String() == mineSorted[0].String()
	if union[0].String() == mineSorted[0].String() && union[0].String() == peersSorted[0].String() {
		// 平局兜底（双方并集最小值相同）：退回旧比大小，端口差异保证严格分出主从。
		initiator = mineSorted[0].String() > peersSorted[0].String()
	}
	if opt.Logger != nil {
		opt.Logger(fmt.Sprintf("P2P 角色：%s（并集最小候选 %s；本机首候选 %s，对端首候选 %s）",
			map[bool]string{true: "主动方", false: "被动方"}[initiator],
			union[0].String(), mineSorted[0].String(), peersSorted[0].String()))
	}

	if initiator {
		// 主动方：逐候选发起，每个候选单独子预算，避免某一个不可达吃光总预算。
		// 候选排序优先「与本地同子网」：这种候选走宿主虚拟网卡 ↔ 虚拟机 /
		// 同交换机直连，不经过 NAT，不会因 UDP conntrack 表项超时后源地址翻转、
		// 被 kcp-go 按 remote 静默丢包而变死链（"P2P 通了几十秒又断、反复重连"
		// 的根因）。同子网不通再依次退到私网、公网反射。
		peersScoped := sortAddrsScoped(peers, localSubnets)
		for _, pa := range peersScoped {
			select {
			case <-runCtx.Done():
				_ = pc.Close()
				return nil, fmt.Errorf("P2P 逐候选直连超时（全部候选不可达）: %w", runCtx.Err())
			default:
			}
			// 诊断：探通前先算清楚"朝这个对端候选发包，内核会选哪个本机地址当源"。
			// 同网段候选的源应当是同网段接口（如 192.168.75.1），方便排障时核对路由。
			if opt.Logger != nil {
				if src := outboundIP([]string{pa.String()}); src != nil {
					opt.Logger(fmt.Sprintf("主动探测候选 %s（本机将以 %s 为源发出 HELLO）", pa.String(), src.String()))
				} else {
					opt.Logger(fmt.Sprintf("主动探测候选 %s", pa.String()))
				}
			}
			dl := time.Now().Add(2500 * time.Millisecond)
			if totalDL, ok := runCtx.Deadline(); ok && totalDL.Before(dl) {
				dl = totalDL
			}
			ac, cancel := context.WithDeadline(runCtx, dl)
			c, err := dialAsInitiator(ac, pc, pa, opt.Token, opt.Logger)
			cancel()
			if err != nil {
				if opt.Logger != nil {
					opt.Logger(fmt.Sprintf("候选 %s 直连失败：%v（若对端日志无『P2P 探测命中』，多半是对端防火墙拦截了入站 UDP；"+
						"可在对端放行本程序或固定 P2P 端口后再试）", pa.String(), err))
				}
				continue
			}
			if opt.Logger != nil {
				opt.Logger("P2P 直连成功，路径 " + c.Peer())
			}
			return c, nil
		}
		_ = pc.Close()
		if sameNAT {
			return nil, fmt.Errorf("同一 NAT 私有地址均不可达，回落中继: %w", ErrSameNAT)
		}
		return nil, errors.New("所有候选地址均无法直连（回落中继）")
	}

	// 被动方：等待主动方 HELLO，拿到其源后回包并建链（用总预算等待即可）。
	c, err := dialAsResponder(runCtx, pc, peers, opt.Token, opt.Logger)
	if err != nil {
		_ = pc.Close()
		if sameNAT {
			return nil, fmt.Errorf("同一 NAT 私有地址均不可达，回落中继: %w", ErrSameNAT)
		}
		return nil, err
	}
	if opt.Logger != nil {
		opt.Logger("P2P 直连成功，路径 " + c.Peer())
	}
	return c, nil
}

// dialAsInitiator 主动方：向候选 pa 持续发裸 HELLO 打开 NAT，收到对端任意 HELLO 后
// 以其源地址作为 KCP 的 remote 建链并握手。单子网下“我们发往 pa 的源”与“对端回包的源”
// 天然相等，KCP 数据通道不会出现源/remote 不一致。
func dialAsInitiator(ctx context.Context, pc *net.UDPConn, pa net.UDPAddr, token string, log func(string)) (*Conn, error) {
	stopRaw := make(chan struct{})
	go func() {
		hello := []byte(helloMagic)
		tk := time.NewTicker(helloInterval)
		defer tk.Stop()
		_, _ = pc.WriteToUDP(hello, &pa) // 立即先发一个，缩短首次命中时延
		for {
			select {
			case <-stopRaw:
				return
			case <-ctx.Done():
				return
			case <-tk.C:
				_, _ = pc.WriteToUDP(hello, &pa)
			}
		}
	}()
	defer close(stopRaw)

	// 等“任意”对端 HELLO——被动方会朝我们的源回包，源即其对端可见的我们。
	peer, err := awaitHelloAny(ctx, pc, log)
	if err != nil {
		return nil, err
	}
	// 探通命中：清掉探测阶段可能残留的读 deadline，把套接字交给 KCP。
	if err := pc.SetReadDeadline(time.Time{}); err != nil {
		return nil, err
	}
	c, err := NewConn(token, pc, &peer)
	if err != nil {
		return nil, fmt.Errorf("建立 P2P 会话失败: %w", err)
	}
	if err := handshake(ctx, c, log); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// dialAsResponder 被动方：先持续朝对端全部候选发探通包（主动“往外发”），
// 再等待主动方 HELLO。拿到其源 Sa 后朝 Sa 回包打开 NAT，并以 Sa 作为 KCP 的
// remote 建链握手。回包方向就是主动方真正发出来的源，因此 KCP 数据通道的
// 源/remote 与主动方严格对称。
//
// 为什么被动方也要“先往外发”：
// Windows Defender 默认拦截“入站 UDP + 未知端口”，但它是状态防火墙——只要本进程
// 先朝某对端地址发过包，就会为这次会话放行来自该对端地址的回包。被动方若只等不发包，
// 对端的首个 HELLO 必被入站规则丢弃、永远收不到，形成“鸡生蛋”死锁（实测 2026-10-06
// 本机 VMware NAT 虚拟机 P2P 始终连不上，根因即此）。让被动方也持续朝对端候选发裸
// HELLO，与主动方互为回程，无需用户手动加任何防火墙规则即可直连。
func dialAsResponder(ctx context.Context, pc *net.UDPConn, peers []net.UDPAddr, token string, log func(string)) (*Conn, error) {
	// 广播探通：朝对端全部候选持续发裸 HELLO，打开本机入站回程。
	// 源端口即本机监听端口，对端回包会命中这些状态而被放行。
	stopBlast := make(chan struct{})
	go func() {
		hello := []byte(helloMagic)
		tk := time.NewTicker(helloInterval)
		defer tk.Stop()
		for _, p := range peers {
			pa := p
			_, _ = pc.WriteToUDP(hello, &pa)
		}
		for {
			select {
			case <-stopBlast:
				return
			case <-ctx.Done():
				return
			case <-tk.C:
				for _, p := range peers {
					pa := p
					_, _ = pc.WriteToUDP(hello, &pa)
				}
			}
		}
	}()
	if log != nil {
		addrs := make([]string, 0, len(peers))
		for i := range peers {
			addrs = append(addrs, peers[i].String())
		}
		log("被动方：持续向对端候选发探通包以打开本机入站回程（候选 " + strings.Join(addrs, " ") + "）")
	}

	peer, err := awaitHelloAny(ctx, pc, log)
	if err != nil {
		return nil, err
	}
	close(stopBlast) // 已收到对端 HELLO，停止向全部候选广播，后续只与对端保持探通
	// 朝主动方源 Sa 回包：保持发送直到握手完成，打开 NAT 并确认双向可达。
	stopRaw := make(chan struct{})
	go func() {
		hello := []byte(helloMagic)
		tk := time.NewTicker(helloInterval)
		defer tk.Stop()
		_, _ = pc.WriteToUDP(hello, &peer)
		for {
			select {
			case <-stopRaw:
				return
			case <-ctx.Done():
				return
			case <-tk.C:
				_, _ = pc.WriteToUDP(hello, &peer)
			}
		}
	}()
	defer close(stopRaw)

	if err := pc.SetReadDeadline(time.Time{}); err != nil {
		return nil, err
	}
	c, err := NewConn(token, pc, &peer)
	if err != nil {
		return nil, fmt.Errorf("建立 P2P 会话失败: %w", err)
	}
	if err := handshake(ctx, c, log); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// awaitHelloAny 等待任意来源的裸 HELLO 数据报，返回其源地址。
// 裸 HELLO 不含敏感数据，后续还有 KCP conv 与端到端加密兜底，故不校验来源。
func awaitHelloAny(ctx context.Context, pc *net.UDPConn, log func(string)) (net.UDPAddr, error) {
	// 清掉可能残留的读 deadline。
	_ = pc.SetReadDeadline(time.Time{})
	buf := make([]byte, 64)
	for {
		if err := ctx.Err(); err != nil {
			return net.UDPAddr{}, fmt.Errorf("P2P 探测未收到对端回应: %w", err)
		}
		// 短 deadline 轮询，保证能响应总预算耗尽。
		if err := pc.SetReadDeadline(time.Now().Add(300 * time.Millisecond)); err != nil {
			return net.UDPAddr{}, err
		}
		n, src, err := pc.ReadFromUDP(buf)
		if err != nil {
			continue // 读超时：继续等下一轮
		}
		if n >= len(helloMagic) && string(buf[:n]) == helloMagic {
			if log != nil {
				log("P2P 探测命中 " + src.String())
			}
			return *src, nil
		}
	}
}

// sortAddrs 把候选地址排序，私网/回环优先、公网反射殿后，且结果确定（便于主从角色比大小）。
func sortAddrs(list []net.UDPAddr) []net.UDPAddr {
	rank := func(a net.UDPAddr) int {
		ip := a.IP
		switch {
		case ip.IsLoopback():
			return 0
		case ip.IsPrivate():
			return 1
		default:
			return 2
		}
	}
	out := append([]net.UDPAddr(nil), list...)
	sort.Slice(out, func(i, j int) bool {
		ri, rj := rank(out[i]), rank(out[j])
		if ri != rj {
			return ri < rj
		}
		return out[i].String() < out[j].String()
	})
	return out
}

// sortAddrsScoped 在 sortAddrs 基础上，把「与本地某接口同子网」的对端候选排到最前。
//
// 为什么需要它：NAT 模式虚拟机（如 VMware NAT）里，受助机与操作员实际就在宿主
// 虚拟网卡（VMnet8 等）的同一网段上——192.168.75.140 ↔ 192.168.75.1 是直连，
// 根本不经过 NAT。但"私网优先"的 plain 排序只按字符串比大小，会把 192.168.1.7
// （经 NAT 转发的路径）排在 192.168.75.1 前面，于是打洞收敛到 NAT 路径。
// NAT 的 UDP conntrack 表项约 30~60 秒超时，超时后回程源地址翻转，被 kcp-go 按
// 会话 remote 静默丢弃，表现为"P2P 通了几十秒又断、反复重连都打不通"。
// 把同子网候选排最前，打洞就收敛到不经 NAT 的直连，源地址恒定，链路稳定。
//
// 注意：本函数只用于主动方"逐个候选去打"的**顺序**，不改变主从角色判定
// （角色仍用 plain sortAddrs 比较首候选字符串），以免引入两端角色不对称。
func sortAddrsScoped(list []net.UDPAddr, local []*net.IPNet) []net.UDPAddr {
	rank := func(a net.UDPAddr) int {
		if sameSubnet(a.IP, local) {
			return 0
		}
		ip := a.IP
		switch {
		case ip.IsLoopback():
			return 1
		case ip.IsPrivate():
			return 2
		default:
			return 3
		}
	}
	out := append([]net.UDPAddr(nil), list...)
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := rank(out[i]), rank(out[j])
		if ri != rj {
			return ri < rj
		}
		return out[i].String() < out[j].String()
	})
	return out
}

// sameSubnet 判断 ip 是否落在本地任一接口子网内（用于"同子网优先"打洞）。
func sameSubnet(ip net.IP, nets []*net.IPNet) bool {
	if ip == nil {
		return false
	}
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// isPublicIP 判断是否为可跨公网直连的公网单播地址（排除私网/回环/链路本地/未指定）。
func isPublicIP(ip net.IP) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() {
		return false
	}
	return true
}

// peerHasIP 判断候选列表里是否含有与给定 IP 相同的地址（用于"同一 NAT"检测）。
func peerHasIP(peers []net.UDPAddr, ip net.IP) bool {
	if ip == nil {
		return false
	}
	for _, p := range peers {
		if p.IP != nil && p.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// ifaceAddr 一个本地接口地址及其子网（用于把"同子网"的对端候选排到最前）。
type ifaceAddr struct {
	addr net.UDPAddr
	net  *net.IPNet
}

// localCandidates 枚举本机所有可用 IPv4 接口地址（同端口）及其子网。
// 虚拟机/多网卡拓扑下，直连路径往往藏在某个非默认路由的网卡上
// （如 VMware/VirtualBox 的宿主虚拟网卡），STUN 反射地址覆盖不到它们。
// 同时返回子网，便于打洞时优先尝试与本地同子网的候选（不经 NAT 的直连）。
func localCandidates(port int) []ifaceAddr {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []ifaceAddr
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipn.IP.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsUnspecified() || ip4.IsLinkLocalUnicast() {
				continue
			}
			sub := &net.IPNet{IP: ip4.Mask(ipn.Mask), Mask: ipn.Mask}
			out = append(out, ifaceAddr{addr: net.UDPAddr{IP: ip4, Port: port}, net: sub})
		}
	}
	return out
}

// ifaceUDPAddrs 抽出候选地址（供发布与排序）。
func ifaceUDPAddrs(in []ifaceAddr) []net.UDPAddr {
	out := make([]net.UDPAddr, 0, len(in))
	for _, a := range in {
		out = append(out, a.addr)
	}
	return out
}

// ifaceSubnets 抽出本地接口子网（用于"同子网优先"判断）。
func ifaceSubnets(in []ifaceAddr) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(in))
	for _, a := range in {
		if a.net != nil {
			out = append(out, a.net)
		}
	}
	return out
}

// dedupAddrs 候选去重并剔除非法项。
func dedupAddrs(list []net.UDPAddr) []net.UDPAddr {
	seen := make(map[string]bool, len(list))
	out := make([]net.UDPAddr, 0, len(list))
	for _, a := range list {
		if a.IP == nil || a.Port == 0 {
			continue
		}
		k := a.String()
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, a)
	}
	return out
}

// handshake 双向探通：一边发 HELLO，一边等对端 HELLO。
//
// 只等"自己发出去有没有回应"是不够的——对称 NAT 下包能出去但回不来，
// 于是看起来"对端回了我 PONG"，实际对端根本没收到我的包。
// 这里改成「收到对端的 HELLO 即成功」，天然要求双向都通。
func handshake(ctx context.Context, c *Conn, log func(string)) error {
	// 6s 窗口（原 3s）：两端进入握手的时刻可能错开（候选交换/STUN 耗时不同），
	// 各自只在窗口内发 HELLO，窗口太窄时后开工的一端会读不到对端的 HELLO 而
	// 误判「探通超时」——直连明明可用却被废弃。放宽一倍，重叠裕量更足。
	_ = c.SetDeadline(time.Now().Add(6 * time.Second))
	defer func() { _ = c.SetDeadline(time.Time{}) }()

	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 64)
		for {
			// 注意：必须直接读底层 KCP 会话（c.sess.Read），不能走 c.Read——
			// c.Read 会把 helloMagic 当作“残留裸探通包”丢弃，而握手信号本身
			// 就是封装成 KCP 数据的 helloMagic，丢了握手就永远完不成。
			n, err := c.sess.Read(buf)
			if err != nil {
				done <- err
				return
			}
			if n >= len(helloMagic) && string(buf[:len(helloMagic)]) == helloMagic {
				// 收到对端探通包：双向可达。
				// 刻意**不回**一个探通包：那一声回应会作为数据被对端读出来，
				// 变成会话开始时的第一帧垃圾数据。两端都在持续发探通包，
				// 各自收到一次即可判定成功，不需要额外的应答。
				done <- nil
				return
			}
		}
	}()

	tk := time.NewTicker(helloInterval)
	defer tk.Stop()
	// 先立刻发一个再进循环：若等到第一个 tick 才发，而此时已收到对端的包，
	// 就会出现"我收得到他、他收不到我"的单向假成功。
	if _, err := c.Write([]byte(helloMagic)); err != nil {
		return fmt.Errorf("P2P 探通包发送失败: %w", err)
	}
	for {
		select {
		case err := <-done:
			if err != nil {
				return fmt.Errorf("P2P 探通未收到对端回应: %w", err)
			}
			// 收尾窗口的在途 HELLO 由 Conn.Read 无条件丢弃，无需计时。
			if log != nil {
				log("P2P 双向探通成功")
			}
			return nil
		case <-ctx.Done():
			return fmt.Errorf("P2P 探通超时: %w", ctx.Err())
		case <-tk.C:
			_, _ = c.Write([]byte(helloMagic))
		}
	}
}

// IsReflexiveLike 判断地址是否像公网可直连地址（用于 UI 提示打洞前景）。
// 仅做粗判断：私有网段/回环基本不可能跨公网直连（除非两端同一内网）。
func IsReflexiveLike(a net.UDPAddr) bool {
	ip := a.IP
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return false
	}
	return true
}
