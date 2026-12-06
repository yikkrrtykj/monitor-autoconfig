// Package ping is the V2.0-B3 Ping domain (B3-1, B3-2): the V1 /ping
// business (infrastructure, AP, player and custom ICMP targets grouped
// and ordered as V1 does), custom Ping targets with DNS resolution
// generations, and their bounded target publication.
//
// ICMP semantics are not re-implemented here: every result is computed by
// infra.ComputeGateways, the B2 gateway calculation (newest scrape decides
// reachability; scrape failure is Unknown, not loss; loss needs 80 %
// coverage; mean / standard deviation need 30 RTTs). This package only
// chooses which series belong to which target (V1 jobs do not share one
// address label) and how targets are grouped.
package ping

import (
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Job categories. Only infra-counted categories may ever enter an
// infrastructure denominator; AP and player targets never do (V1 铁律 1/2).
const (
	CategoryLAN    = "lan"
	CategoryISP    = "isp"
	CategoryServer = "server"
	CategoryAP     = "ap"
	CategoryPlayer = "player"
	CategoryCustom = "custom"
)

// Group codes (language neutral; labels belong to the frontend).
const (
	GroupCore         = "core"
	GroupDistribution = "distribution"
	GroupStage        = "stage"
	GroupFirewallVIP  = "firewall_vip"
	GroupFirewallUnit = "firewall_unit"
	GroupISP          = "isp"
	GroupServer       = "server"
	GroupAP           = "ap_icmp"
	GroupPlayer       = "player"
	GroupCustom       = "custom"
)

// Job is the V1 contract of one Blackbox ICMP job
// (bigscreen/ping/model.js jobs, prometheus-gen-config.sh relabeling).
type Job struct {
	Name     string
	Category string
	Group    string
	// AddrLabel carries the probed address: target_ip for every infra job
	// and custom-ping (whose instance is the custom_id), instance for
	// player-ping (V1 relabels __param_target into instance there).
	AddrLabel string
}

// Jobs in V1 order (model.js jobOrder; custom-ping last, as the V1 wall).
var Jobs = []Job{
	{"infra-core-ping", CategoryLAN, GroupCore, "target_ip"},
	{"infra-dist-ping", CategoryLAN, GroupDistribution, "target_ip"},
	{"infra-fw-ping", CategoryLAN, GroupFirewallVIP, "target_ip"},
	{"infra-fw-unit-ping", CategoryLAN, GroupFirewallUnit, "target_ip"},
	{"infra-isp-ping", CategoryISP, GroupISP, "target_ip"},
	{"infra-srv-ping", CategoryServer, GroupServer, "target_ip"},
	{"infra-ap-ping", CategoryAP, GroupAP, "target_ip"},
	{"player-ping", CategoryPlayer, GroupPlayer, "instance"},
	{"custom-ping", CategoryCustom, GroupCustom, "target_ip"},
}

var jobIndex = func() map[string]int {
	m := map[string]int{}
	for i, j := range Jobs {
		m[j.Name] = i
	}
	return m
}()

// JobByName returns the V1 job contract.
func JobByName(name string) (Job, bool) {
	i, ok := jobIndex[name]
	if !ok {
		return Job{}, false
	}
	return Jobs[i], true
}

// WallGroups is the V1 group order of the Ping wall (model.js wallGroups:
// Core, FW, FW Unit, ISP, Stage, Dist, Server, AP, Custom); the player
// domain is reported separately.
var WallGroups = []string{GroupCore, GroupFirewallVIP, GroupFirewallUnit, GroupISP, GroupStage, GroupDistribution, GroupServer, GroupAP, GroupCustom}

// GroupRank is the wall order of a group (unknown groups last).
func GroupRank(g string) int {
	for i, w := range WallGroups {
		if w == g {
			return i
		}
	}
	if g == GroupPlayer {
		return len(WallGroups)
	}
	return len(WallGroups) + 1
}

// InfraCounted reports whether a category may enter an infrastructure
// health denominator. AP, player and custom targets never do.
func InfraCounted(category string) bool {
	return category == CategoryLAN || category == CategoryISP || category == CategoryServer
}

// DefaultStageTerms is V1's stageDeviceFilter default.
var DefaultStageTerms = []string{"stage", "wutai", "舞台"}

// IsStage reports whether a distribution switch name marks it as a stage
// switch (V1: case-insensitive substring of any configured term).
func IsStage(name string, terms []string) bool {
	low := strings.ToLower(name)
	for _, t := range terms {
		if t != "" && strings.Contains(low, strings.ToLower(t)) {
			return true
		}
	}
	return false
}

// NaturalLess compares like V1's localeCompare(..., {numeric: true}) for
// the names that matter here: digit runs compare by value, other runes
// case-insensitively; ties fall back to byte order so the order is total.
func NaturalLess(a, b string) bool {
	if c := naturalCompare(a, b); c != 0 {
		return c < 0
	}
	return a < b
}

func naturalCompare(a, b string) int {
	for a != "" && b != "" {
		ra, _ := utf8.DecodeRuneInString(a)
		rb, _ := utf8.DecodeRuneInString(b)
		if unicode.IsDigit(ra) && unicode.IsDigit(rb) {
			da, db := digitRun(a), digitRun(b)
			na, nb := strings.TrimLeft(da, "0"), strings.TrimLeft(db, "0")
			if len(na) != len(nb) {
				if len(na) < len(nb) {
					return -1
				}
				return 1
			}
			if na != nb {
				if na < nb {
					return -1
				}
				return 1
			}
			a, b = a[len(da):], b[len(db):]
			continue
		}
		la, lb := unicode.ToLower(ra), unicode.ToLower(rb)
		if la != lb {
			if la < lb {
				return -1
			}
			return 1
		}
		a, b = a[utf8.RuneLen(ra):], b[utf8.RuneLen(rb):]
	}
	switch {
	case a == "" && b == "":
		return 0
	case a == "":
		return -1
	}
	return 1
}

func digitRun(s string) string {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return s[:i]
}

// SortTargets orders targets as V1 does: job order, then name (numeric
// aware), then the stable key.
func SortTargets(ts []Result) {
	sort.SliceStable(ts, func(i, j int) bool {
		a, b := ts[i], ts[j]
		if ja, jb := jobIndex[a.Job], jobIndex[b.Job]; ja != jb {
			return ja < jb
		}
		if c := naturalCompare(a.Name, b.Name); c != 0 {
			return c < 0
		}
		return a.Key < b.Key
	})
}

func sortStrings(s []string) { sort.Strings(s) }
