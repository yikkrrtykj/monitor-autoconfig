package infra

import (
	"strings"
	"testing"
	"time"
)

func parseWS(t *testing.T, body string) (Plan, error) {
	t.Helper()
	return ParseFile(strings.NewReader(`{"workspaces":[{"workspace_id":"ws",` + body + `}]}`))
}

// B2-R04/R05: ICMP thresholds and wireless scope are validated; nothing is
// assumed when they are absent, and no AP target path is configurable.
func TestConfigICMPAndWirelessValidation(t *testing.T) {
	p, err := parseWS(t, `"icmp":{"loss_pct":5,"rtt_ms":50,"intervals":{"infra-isp-ping":"1s","infra-ap-ping":"5s"}}`)
	if err != nil {
		t.Fatal(err)
	}
	c := p.Workspaces[0]
	if *c.ICMP.Quality.LossPct != 5 || *c.ICMP.Quality.RTTMs != 50 || c.ICMP.Intervals["infra-isp-ping"] != time.Second {
		t.Fatalf("icmp %+v", c.ICMP)
	}
	if p, _ := parseWS(t, `"gateways":[]`); p.Workspaces[0].ICMP.Quality.LossPct != nil {
		t.Fatal("thresholds assumed when not configured")
	}
	for _, bad := range []string{
		`"icmp":{"loss_pct":0}`, `"icmp":{"loss_pct":101}`, `"icmp":{"rtt_ms":-1}`,
		`"icmp":{"intervals":{"unknown-job":"1s"}}`, `"icmp":{"intervals":{"infra-isp-ping":"1500ms"}}`, `"icmp":{"intervals":{"infra-isp-ping":"2m"}}`,
		`"wireless":{"enabled":true,"sites":["default"],"ap_ranges":["10.0.0.0/16"]}`,
		`"wireless":{"enabled":true,"controller":"unpoller:9130","ap_ranges":["10.0.0.0/16"]}`,
		`"wireless":{"enabled":true,"controller":"unpoller:9130","sites":["default","default"],"ap_ranges":["10.0.0.0/16"]}`,
		`"wireless":{"enabled":true,"controller":"unpoller:9130","sites":["default"]}`,
		`"wireless":{"enabled":true,"controller":"unpoller:9130","sites":["default"],"ap_ranges":["10.0.0.1/16"]}`,
		`"wireless":{"enabled":true,"controller":"unpoller:9130","sites":["default"],"ap_ranges":["0.0.0.0/0"]}`,
		`"wireless":{"enabled":true,"controller":"unpoller:9130","sites":["default"],"ap_ranges":["2001:db8::/32"]}`,
		`"wireless":{"enabled":true,"controller":"unpoller:9130","sites":["default"],"ap_ranges":["10.0.0.0/16"],"ap_target_file":"/etc/x.json"}`,
	} {
		if _, err := parseWS(t, bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	p, err = parseWS(t, `"wireless":{"enabled":true,"controller":"unpoller:9130","sites":["b","a"],"ap_ranges":["10.20.0.0/16"],"publish_targets":true}`)
	if err != nil {
		t.Fatal(err)
	}
	if w := p.Workspaces[0].Wireless; w.Sites[0] != "a" || len(w.APRanges) != 1 || !w.PublishTargets || w.LabelContractVerified || w.CanPublish() {
		t.Fatalf("wireless %+v", w)
	}
	p, err = parseWS(t, `"wireless":{"enabled":true,"controller":"unpoller:9130","sites":["a"],"ap_ranges":["10.20.0.0/16"],"publish_targets":true,"label_contract_verified":true}`)
	if err != nil {
		t.Fatal(err)
	}
	if w := p.Workspaces[0].Wireless; !w.LabelContractVerified || !w.CanPublish() {
		t.Fatalf("verified wireless %+v", w)
	}
}
