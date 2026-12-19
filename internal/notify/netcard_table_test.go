package notify

import (
	"strings"
	"testing"
)

// A flap seen in the forwarding table says so in its reason line.
func TestNetCardTableFlapReason(t *testing.T) {
	m := Message{Kind: "firing", Subject: "acc-1", Detail: map[string]string{DetailClass: ClassNetMACFlap, DetailAddress: "10.0.0.2",
		"mac": "00:11:22:33:44:55", "vlan": "10", "port_a": "Gi1/0/3", "port_b": "Gi1/0/48", "moves": "3", "window_seconds": "45", "source": "mac_table"}}
	_, lines, ok := netCard(m, "zh-CN", "：", "")
	all := strings.Join(lines, "\n")
	if !ok || !strings.Contains(all, "交换机 MAC 表连续几次读到端口在变") || !strings.Contains(all, "Gi1/0/3 ↔ Gi1/0/48") || !strings.Contains(all, "45 秒移动次数：3 次") {
		t.Fatalf("table flap card:\n%s", all)
	}
	delete(m.Detail, "source")
	_, lines, _ = netCard(m, "en-US", ": ", "")
	if all := strings.Join(lines, "\n"); strings.Contains(all, "MAC table") || !strings.Contains(all, "MAC flap") {
		t.Fatalf("log flap card:\n%s", all)
	}
}
