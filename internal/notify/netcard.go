package notify

import (
	"fmt"
	"strings"
)

// netCardText is V1's network syslog card wording
// (alertmanager-feishu-bridge.py build_network_syslog_card,
// network_syslog.py titles and hints, feishu_bridge/alert_reason.py).
type netClassText struct{ firing, resolved string }

var netClasses = map[string]map[string]netClassText{
	"zh-CN": {
		ClassNetInterconnect: {"🟠 接入口疑似串线", "🟢 接入口疑似串线恢复"},
		ClassNetMACFlap:      {"🟠 普通 MAC 频繁漂移", "🟢 MAC 漂移恢复"},
		ClassNetGatewayMAC:   {"🟠 网关 MAC 异常移动", "🟢 网关 MAC 恢复正常"},
		ClassNetErrDisable:   {"🟠 接口被保护关闭", "🟢 接口保护恢复"},
		ClassNetBPDU:         {"🟠 BPDU 保护触发", "🟢 BPDU 保护恢复"},
		ClassNetLoopback:     {"🟠 端口检测到回环", "🟢 端口回环恢复"},
		ClassNetStorm:        {"🟠 广播/组播风暴", "🟢 广播/组播风暴恢复"},
	},
	"en-US": {
		ClassNetInterconnect: {"🟠 Access ports likely cross-patched", "🟢 Access port cross-patch cleared"},
		ClassNetMACFlap:      {"🟠 MAC address flapping", "🟢 MAC flapping stopped"},
		ClassNetGatewayMAC:   {"🟠 Gateway MAC moved unexpectedly", "🟢 Gateway MAC back to normal"},
		ClassNetErrDisable:   {"🟠 Port shut down by protection", "🟢 Port protection cleared"},
		ClassNetBPDU:         {"🟠 BPDU guard triggered", "🟢 BPDU guard cleared"},
		ClassNetLoopback:     {"🟠 Loopback detected on port", "🟢 Port loopback cleared"},
		ClassNetStorm:        {"🟠 Broadcast / multicast storm", "🟢 Broadcast / multicast storm cleared"},
	},
}

var netText = map[string]map[string]string{
	"zh-CN": {
		"device": "🖥 设备", "port": "🔌 接口", "local": "🔌 本地接口", "peer": "🔁 对端", "reason": "📋 原因",
		"mac": "🔗 MAC", "vlan": "🏷 VLAN", "normal": "✅ 正常上联", "unusual": "⚠️ 异常接口", "ports": "🔌 涉及接口",
		"moves": "🔁 %s 秒移动次数：%s 次", "hint": "🧭 判断", "errdisable": "🟠 状态：Err-disable",
		"recovered": "🟢 状态：已恢复", "took": "⏳ 恢复耗时", "unparsed": "未解析到", "unknown": "未知",
		"flap_reason":  "MAC flap（MAC地址漂移）",
		"flap_table":   "MAC flap（MAC地址漂移，交换机 MAC 表连续几次读到端口在变）",
		"hint_jump":    "关键网关 MAC 在正常上联和其他接口之间移动，可能存在二层环路、错误跳线或网关双主。",
		"hint_gateway": "关键网关 MAC 在统计窗口内频繁移动；若两端都是正常 HA 上联，先核对主备切换，否则检查二层环路、错误跳线或网关双主。",
		"hint_mac":     "同一个 MAC 在两个接口之间频繁学习，常见于二层环路、无线桥接、AP Mesh/第二网口或错误跳线。",
		"link-flap":    "链路频繁抖动", "bpduguard": "BPDU保护触发", "bpdu-guard": "BPDU保护触发",
		"loopback": "检测到二层环路", "loop-back": "检测到二层环路",
	},
	"en-US": {
		"device": "🖥 Device", "port": "🔌 Port", "local": "🔌 Local port", "peer": "🔁 Peer", "reason": "📋 Reason",
		"mac": "🔗 MAC", "vlan": "🏷 VLAN", "normal": "✅ Normal uplink", "unusual": "⚠️ Unexpected port", "ports": "🔌 Ports",
		"moves": "🔁 Moves in %s s: %s", "hint": "🧭 Assessment", "errdisable": "🟠 Status: err-disabled",
		"recovered": "🟢 Status: recovered", "took": "⏳ Recovered after", "unparsed": "not parsed", "unknown": "unknown",
		"flap_reason":  "MAC flap",
		"flap_table":   "MAC flap (the switch's MAC table showed the port changing read after read)",
		"hint_jump":    "A critical gateway MAC moved between its normal uplink and another port: likely a layer 2 loop, a wrong patch or a dual-active gateway.",
		"hint_gateway": "A critical gateway MAC moved often within the window; if both ends are normal HA uplinks, check the failover, otherwise a layer 2 loop, a wrong patch or a dual-active gateway.",
		"hint_mac":     "The same MAC is learned on two ports in turn, usually a layer 2 loop, a wireless bridge, an AP mesh / second port or a wrong patch.",
		"link-flap":    "link flapping", "bpduguard": "BPDU guard", "bpdu-guard": "BPDU guard",
		"loopback": "layer 2 loop", "loop-back": "layer 2 loop",
	},
}

// errDisableReason keeps the switch's raw reason and adds V1's hint.
func errDisableReason(raw, lang string) string {
	t := netText[lang]
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return t["unknown"]
	}
	n := strings.Join(strings.FieldsFunc(strings.ToLower(raw), func(r rune) bool { return r == ' ' || r == '_' || r == '\t' }), "-")
	switch n {
	case "link-flap", "bpduguard", "bpdu-guard", "loopback", "loop-back":
		if lang == "zh-CN" {
			return raw + "（" + t[n] + "）"
		}
		return raw + " (" + t[n] + ")"
	}
	return raw
}

// netCard renders a network event card's title and lines (without the
// common time and mention lines). ok is false for other classes.
func netCard(m Message, lang, colon string, duration string) (title string, lines []string, ok bool) {
	class := m.Detail[DetailClass]
	ct, ok := netClasses[lang][class]
	if !ok {
		return "", nil, false
	}
	t := netText[lang]
	d := func(k string) string { return escape(m.Detail[k]) }
	line := func(label, v string) { lines = append(lines, label+colon+v) }
	firing := m.Kind == "firing"
	if firing {
		title = ct.firing
	} else {
		title = ct.resolved
	}
	dev := escape(m.Subject)
	if a := m.Detail[DetailAddress]; a != "" && a != m.Subject {
		dev += " (" + escape(a) + ")"
	}
	line(t["device"], dev)
	port := d("port")
	switch class {
	case ClassNetInterconnect:
		line(t["local"], port+" / VLAN "+d("local_vlan"))
		line(t["peer"], strings.TrimSpace(d("peer_device")+" "+d("peer_port"))+" / VLAN "+d("peer_vlan"))
	case ClassNetMACFlap, ClassNetGatewayMAC:
		if m.Detail["source"] == "mac_table" {
			line(t["reason"], t["flap_table"])
		} else {
			line(t["reason"], t["flap_reason"])
		}
		line(t["mac"], d("mac"))
		line(t["vlan"], d("vlan"))
		if n, u := d("normal_port"), d("abnormal_port"); n != "" && u != "" {
			line(t["normal"], n)
			line(t["unusual"], u)
		} else {
			line(t["ports"], d("port_a")+" ↔ "+d("port_b"))
		}
		if mv := d("moves"); mv != "" {
			lines = append(lines, fmt.Sprintf(t["moves"], d("window_seconds"), mv))
		}
		hint := t["hint_mac"]
		switch {
		case class == ClassNetGatewayMAC && d("normal_port") != "":
			hint = t["hint_jump"]
		case class == ClassNetGatewayMAC:
			hint = t["hint_gateway"]
		}
		line(t["hint"], hint)
	case ClassNetErrDisable:
		if port == "" {
			port = t["unknown"]
		}
		line(t["port"], port)
		if firing {
			lines = append(lines, t["errdisable"])
		}
		line(t["reason"], escape(errDisableReason(m.Detail["reason"], lang)))
	case ClassNetBPDU:
		if port == "" {
			port = t["unparsed"]
		}
		line(t["port"], port)
		if r := m.Detail["reason"]; r != "" {
			line(t["reason"], escape(errDisableReason(r, lang)))
		}
	default:
		if port == "" {
			port = t["unparsed"]
		}
		line(t["port"], port)
	}
	if !firing {
		lines = append(lines, t["recovered"])
		line(t["took"], duration)
	}
	return title, lines, true
}
