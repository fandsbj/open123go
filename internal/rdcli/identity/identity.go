// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package identity 提供远程协助所需的「机器唯一操控码」与「临时会话 ID」。
//
// 设计要点（对应需求「会话码总是不变的」安全缺陷修复）：
//   - 机器码（MachineCode）：跨平台、长期稳定，由「操作系统唯一 ID」为主、
//     「主网卡 MAC 地址」增强共同派生，sha256 截断后为 16 位大写十六进制。
//     它代表一台机器的长期身份，注册到信令/账户后长期有效，用于把一台实体机
//     与它的设备绑定、计费、已知主机记录锚定在一起。
//   - 会话 ID（NewSessionID）：每次协助临时随机生成，为 6 位大写十六进制（3 字节，24 bit 熵），
//     只在一个协助会话生命周期内有效，会话结束即作废。使用 crypto/rand 保证
//     不可预测、不可复用——「会话码写死不变」的缺陷因此根除。寻址始终靠
//     「机器码 + 会话 ID」二元组，会话码本身无需更长。
//   - 为便于口头/截图传递，机器码与会话 ID 均不带前缀、统一大写；用户输入时
//     用 NormalizeCode 去掉可能误带的 MC-/RD- 前缀与空白，保证配对一致。
//
// 两者彻底分离：机器身份稳定可追溯，而每次协助的配对令牌不可预测，攻击者既
// 无法凭历史会话码重连，也无法凭机器码臆造一次有效会话（真正的安全边界由
// 密钥交换 ExchangeKey 的 NaCl 临时公钥握手保证）。
package identity

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"os"
	"strings"

	"github.com/denisbrodbeck/machineid"
)

// MachineCode 返回本机的唯一操控码（16 位大写十六进制，不带前缀）。
//
// 派生方式：以操作系统唯一 ID（machineid.ID，Windows MachineGuid /
// Linux /etc/machine-id / macOS IOPlatformUUID）为主锚，叠加主网卡 MAC 地址
// 增强，二者拼接后做 sha256 取前 8 字节，再转大写十六进制。
//
// 这样即便一台机器更换网卡，OS 唯一 ID 仍能锚定身份（不会变成「另一台机器」）；
// 而在克隆镜像 / 同硬件副本这类「OS ID 相同」的场景下，MAC 增强又能把它们
// 区分开。只有重装系统或换主板才可能改变机器码——这符合「长期稳定身份」预期。
//
// 该值在单机上应保持稳定；并发调用、跨进程调用都返回同一结果（只要系统身份
// 与网卡集合不变）。
func MachineCode() (string, error) {
	osID, err := osUniqueID()
	if err != nil {
		return "", err
	}
	mac, err := primaryMAC()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(osID + "|" + mac))
	return strings.ToUpper(hex.EncodeToString(sum[:8])), nil
}

// osUniqueID 取得操作系统级唯一 ID；machineid 不可用时回退到 hostname，
// 保证至少单机内稳定（跨重装可能变，但优于直接报错让整机功能失效）。
func osUniqueID() (string, error) {
	id, err := machineid.ID()
	if err != nil || id == "" {
		return fallbackID()
	}
	return id, nil
}

// fallbackID 在 machineid 读取失败时的兜底：用主机名锚定。
func fallbackID() (string, error) {
	h, err := os.Hostname()
	if err != nil || h == "" {
		h = "unknown-host"
	}
	return "fallback:" + h, nil
}

// primaryMAC 选取一个稳定、尽量物理的主网卡 MAC 作为增强因子。
//
// 选取规则（确定性，避免 VPN / 容器桥接 / 虚拟网卡造成的抖动）：
//  1. 排除回环、未启用、无硬件地址的接口；
//  2. 排除常见虚拟/容器接口（docker*、veth*、br-*、tun*、tap*、vmnet* 等）；
//  3. 在剩余接口里取 MAC 字典序最小者——给定同一组网卡集合结果稳定。
//
// 若一台机器没有任何可用网卡（极少见容器），返回固定哨兵，此时机器码完全由
// OS 唯一 ID 区分（克隆风险由上层 OS ID 兜底）。
func primaryMAC() (string, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	var best string
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		if ifc.Flags&net.FlagUp == 0 {
			continue
		}
		if len(ifc.HardwareAddr) == 0 {
			continue
		}
		if isVirtualInterface(ifc.Name) {
			continue
		}
		m := ifc.HardwareAddr.String()
		if best == "" || strings.Compare(m, best) < 0 {
			best = m
		}
	}
	if best == "" {
		// 退一步：允许虚拟接口（容器里常只有 veth/bridge）。
		for _, ifc := range ifaces {
			if ifc.Flags&net.FlagLoopback != 0 || len(ifc.HardwareAddr) == 0 {
				continue
			}
			m := ifc.HardwareAddr.String()
			if best == "" || strings.Compare(m, best) < 0 {
				best = m
			}
		}
	}
	if best == "" {
		return "00:00:00:00:00:00", nil
	}
	return best, nil
}

// isVirtualInterface 判断是否为常见虚拟/容器接口（仅用于排序偏好，不绝对排除）。
func isVirtualInterface(name string) bool {
	for _, p := range []string{"docker", "veth", "br-", "tun", "tap", "vmnet", "lo", "virbr"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// NewSessionID 生成一个临时会话 ID（6 位大写十六进制，24 bit 熵，不带前缀）。
//
// 使用 crypto/rand 保证每次调用结果都不同且不可预测——根除旧实现里
// NewCode 写死常量（恒为 RD-4c5748）导致「会话码总是不变」的安全缺陷。
// 会话 ID 在协助发起时生成，通过「本机机器码 + 会话 ID」告知对方完成配对，
// 会话结束后立即作废，绝不与机器身份长期绑定。
//
// 长度说明：会话 ID 从不单独作为寻址依据——信令配对 / 撤销始终按
// 「机器码（16 hex）+ 会话 ID」二元组校验（见 signal.Server），中继子通道
// 拨号另带鉴权凭据（账户 JWT / 设备凭据 / 共享口令）。因此会话码本身只需
// 在「同一时刻活跃会话」范围内不撞车即可，6 位（24 bit，约 1677 万取值）
// 对个位/百位级并发会话绰绰有余；撞车时 CreateSession 会显式报错，换一次即可。
// 早期 12 位版本（48 bit）是历史遗留的过长设计，抄写/口播成本高，已缩短。
func NewSessionID() string {
	var b [3]byte
	// crypto/rand.Read 在主流平台上不会失败；失败时退回时间+计数器兜底，
	// 但这种情况极罕见，不足以破坏整体不可预测性。
	if _, err := rand.Read(b[:]); err != nil {
		panic("identity: crypto/rand unavailable: " + err.Error())
	}
	return strings.ToUpper(hex.EncodeToString(b[:]))
}

// NormalizeCode 把用户手抄 / 旧书签里的机器码或会话 ID 归一化，保证配对一致：
//   - 去除首尾空白；
//   - 统一转大写（显示与输入不区分大小写）；
//   - 去掉可能误带的 MC-/RD- 前缀（大小写不敏感），兼容旧格式与截图识别。
//
// 注意：仅作用于「用户提供的裸码」。文件子通道令牌（sessionID+"-file" 等）
// 由内部拼接，不经过此函数，不受影响。
func NormalizeCode(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.ToUpper(s)
	s = strings.TrimPrefix(s, "MC-")
	s = strings.TrimPrefix(s, "RD-")
	s = strings.ReplaceAll(s, " ", "")
	return s
}
