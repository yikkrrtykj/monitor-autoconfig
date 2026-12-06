package snmp

import (
	"context"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
)

// Section statuses: what one MIB section of a run proved.
const (
	SectionComplete     = "complete"      // fully read
	SectionEmpty        = "empty"         // supported (probe answered) and truly empty
	SectionUnsupported  = "unsupported"   // the probe object does not exist on the agent
	SectionTruncated    = "truncated"     // a row/step limit stopped the walk
	SectionTimeout      = "timeout"       // the run deadline or no response
	SectionError        = "error"         // another failure; rows are partial
	SectionParseError   = "parse_error"   // rows read, some could not be parsed
	SectionNotRequested = "not_requested" // not configured for this target
)

// Section is the outcome of one MIB section.
type Section struct {
	Status      string `json:"status"`
	Rows        int    `json:"rows"`
	ParseErrors int    `json:"parse_errors,omitempty"`
	Error       string `json:"error,omitempty"` // category only
}

// Usable reports a section whose rows are a full statement (complete or
// truly empty).
func (s Section) Usable() bool { return s.Status == SectionComplete || s.Status == SectionEmpty }

// System is the identity GET.
type System struct {
	SysObjectID string `json:"sys_object_id"`
	SysName     string `json:"sys_name"`
	SysDescr    string `json:"sys_descr"`
	// UptimeTicks is sysUpTime (hundredths of a second, 32-bit).
	UptimeTicks uint32 `json:"uptime_ticks"`
	// IfNumber is IF-MIB ifNumber; -1 when the agent does not report it.
	IfNumber int `json:"if_number"`
}

// IfRow is one interface.
type IfRow struct {
	IfIndex     int    `json:"if_index"`
	Name        string `json:"name"` // ifName, else ifDescr
	Descr       string `json:"descr,omitempty"`
	Alias       string `json:"alias,omitempty"`
	Type        int    `json:"if_type"`
	AdminStatus int    `json:"admin_status,omitempty"`
	OperStatus  int    `json:"oper_status,omitempty"`
	// LagParent is the ifIndex of the aggregate the port belongs to (0: none).
	LagParent int `json:"lag_parent,omitempty"`
}

// EntityRow is one ENTITY-MIB physical entity.
type EntityRow struct {
	Index       int    `json:"index"`
	Class       int    `json:"class"`
	ContainedIn int    `json:"contained_in"`
	RelPos      int    `json:"rel_pos"`
	Name        string `json:"name,omitempty"`
	Descr       string `json:"descr,omitempty"`
	Serial      string `json:"serial,omitempty"`
	Model       string `json:"model,omitempty"`
}

// EntityAlias is one entAliasMappingTable row whose target is an ifIndex:
// the physical entity (a port) that the interface is.
type EntityAlias struct {
	Physical int `json:"physical"`
	IfIndex  int `json:"if_index"`
}

// StackMember is one CISCO-STACKWISE-MIB switch row.
type StackMember struct {
	EntPhysicalIndex int `json:"ent_physical_index"`
	Number           int `json:"number"`
	// Role: 1 master, 2 member, 3 notMember, 4 standby.
	Role  int `json:"role"`
	State int `json:"state"`
}

// LLDPNeighbor is one lldpRemTable row with its local port.
type LLDPNeighbor struct {
	LocalPortNum     int    `json:"local_port_num"`
	LocalPortID      string `json:"local_port_id,omitempty"`
	LocalPortDesc    string `json:"local_port_desc,omitempty"`
	ChassisIDSubtype int    `json:"chassis_id_subtype"`
	ChassisID        string `json:"chassis_id"` // MAC text for subtype 4, printable otherwise
	PortIDSubtype    int    `json:"port_id_subtype"`
	PortID           string `json:"port_id"`
	PortDesc         string `json:"port_desc,omitempty"`
	SysName          string `json:"sys_name,omitempty"`
}

// CDPNeighbor is one cdpCacheTable row.
type CDPNeighbor struct {
	LocalIfIndex int    `json:"local_if_index"`
	DeviceID     string `json:"device_id"`
	DevicePort   string `json:"device_port"`
	Address      string `json:"address,omitempty"`
}

// FDBEntry is one learned forwarding entry.
type FDBEntry struct {
	MAC     string `json:"mac"`
	FDBID   int    `json:"fdb_id,omitempty"` // Q-BRIDGE filtering database (VLAN on most switches)
	IfIndex int    `json:"if_index"`
}

// Report is one collection run against one target.
type Report struct {
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
	// SystemOK is false when the identity GET failed: there is then no
	// observation at all.
	SystemOK   bool               `json:"system_ok"`
	System     System             `json:"system"`
	Sections   map[string]Section `json:"sections"`
	Interfaces []IfRow            `json:"interfaces,omitempty"`
	Entities   []EntityRow        `json:"entities,omitempty"`
	// EntityAliases maps port entities to ifIndex (ENTITY-MIB alias
	// mapping); EntityAliasStatus is its walk status (a Section status;
	// empty when ENTITY was not read).
	EntityAliases     []EntityAlias  `json:"entity_aliases,omitempty"`
	EntityAliasStatus string         `json:"entity_alias_status,omitempty"`
	Stack             []StackMember  `json:"stack,omitempty"`
	LLDP              []LLDPNeighbor `json:"lldp,omitempty"`
	LocalChassis      LLDPChassis    `json:"local_chassis"`
	CDP               []CDPNeighbor  `json:"cdp,omitempty"`
	FDB               []FDBEntry     `json:"fdb,omitempty"`
	// FDBStatusMissing and FDBNotLearned count forwarding rows left out
	// because their status is absent/unreadable or not learned(3).
	FDBStatusMissing int `json:"fdb_status_missing,omitempty"`
	FDBNotLearned    int `json:"fdb_not_learned,omitempty"`
	// WAN is the wan section's evidence (nil when not requested).
	WAN *WANEvidence `json:"wan,omitempty"`
	// ARP is the IPv4 neighbor cache read when arp capability is requested.
	ARP        []ARPEntry `json:"arp,omitempty"`
	ARPInvalid int        `json:"arp_invalid,omitempty"`
	Usage      Usage      `json:"usage"`
	// Error is the category of the failure that ended the run early.
	Error string `json:"error,omitempty"`
}

// LLDPChassis is the agent's own LLDP chassis ID.
type LLDPChassis struct {
	Subtype int    `json:"subtype"`
	ID      string `json:"id,omitempty"`
}

// Collector reads the configured capabilities from one session.
type Collector struct {
	// MaxFDBRows bounds the forwarding table read per run.
	MaxFDBRows int
	// MaxNeighbors bounds LLDP/CDP rows per run.
	MaxNeighbors int
	// MaxARPRows bounds the ARP table read per run.
	MaxARPRows int
}

// Collect runs the capabilities in a fixed order. The identity GET comes
// first; when it fails nothing else is attempted. A failed or truncated
// section never stops the sections after it unless the run itself is out
// of time or budget.
func (c Collector) Collect(ctx context.Context, s *Session, caps map[string]bool) (r Report) {
	r = Report{Started: time.Now(), Sections: map[string]Section{}}
	defer func() { r.Finished, r.Usage = time.Now(), s.Usage() }()
	if !c.system(ctx, s, &r) {
		return r
	}
	steps := []struct {
		cap string
		fn  func(context.Context, *Session, *Report)
	}{
		{CapIfMIB, c.ifmib}, {CapLAG, c.lag}, {CapEntity, c.entity}, {CapStackWise, c.stackwise},
		{CapLLDP, c.lldp}, {CapCDP, c.cdp}, {CapFDB, c.fdb}, {CapARP, c.arp},
		{CapWAN, func(ctx context.Context, s *Session, r *Report) {
			c.wan(ctx, s, r)
			r.Sections[CapWAN] = wanSectionStatus(r.WAN)
		}},
	}
	for _, st := range steps {
		if !caps[st.cap] {
			r.Sections[st.cap] = Section{Status: SectionNotRequested}
			continue
		}
		if err := ctx.Err(); err != nil {
			r.Sections[st.cap] = Section{Status: SectionTimeout, Error: classify(ctx, err).Category}
			continue
		}
		if err := s.budget(); err != nil {
			r.Sections[st.cap] = Section{Status: SectionError, Error: ErrBudget}
			continue
		}
		st.fn(ctx, s, &r)
	}
	return r
}

func failedSection(err *Error, rows int) Section {
	if err == nil {
		return Section{Status: SectionError, Rows: rows}
	}
	if err.Category == ErrTimeout || err.Category == ErrCanceled {
		return Section{Status: SectionTimeout, Rows: rows, Error: err.Category}
	}
	return Section{Status: SectionError, Rows: rows, Error: err.Category}
}

func (c Collector) system(ctx context.Context, s *Session, r *Report) bool {
	vals, err := s.Get(ctx, []OID{oidSysObjectID, oidSysUpTime, oidSysName, oidSysDescr, oidIfNumber})
	if err != nil {
		r.Sections[CapSystem] = failedSection(classify(ctx, err), 0)
		r.Error = r.Sections[CapSystem].Error
		return false
	}
	oid, up := vals[oidSysObjectID.String()], vals[oidSysUpTime.String()]
	if oid.Kind != KindOID || up.Kind != KindTimeTicks || up.Uint > 1<<32-1 {
		// Without sysObjectID and sysUpTime there is no identity or boot
		// evidence: no observation.
		r.Sections[CapSystem] = Section{Status: SectionParseError, ParseErrors: 1}
		r.Error = ErrProtocol
		return false
	}
	r.System.SysObjectID = oid.Text
	r.System.UptimeTicks = uint32(up.Uint)
	r.System.SysName, _ = vals[oidSysName.String()].AsString()
	r.System.SysDescr, _ = vals[oidSysDescr.String()].AsString()
	r.System.IfNumber = -1
	if n, ok := vals[oidIfNumber.String()].AsInt(); ok && n >= 0 && n <= 1<<20 {
		r.System.IfNumber = int(n)
	}
	r.SystemOK = true
	r.Sections[CapSystem] = Section{Status: SectionComplete, Rows: 1}
	return true
}

// table walks columns and gathers them by row index. Status is the worst
// column status; rows are kept even when a later column fails.
type table struct {
	rows   map[string]map[int]Varbind // index -> column position -> value
	status string
	err    *Error
	count  int
}

func walkColumns(ctx context.Context, s *Session, maxRows int, cols ...OID) table {
	t := table{rows: map[string]map[int]Varbind{}, status: SectionComplete}
	empty := true
	for pos, col := range cols {
		res := s.Walk(ctx, col, maxRows)
		for _, v := range res.Rows {
			idx := v.OID.Suffix(col).String()
			if t.rows[idx] == nil {
				t.rows[idx] = map[int]Varbind{}
			}
			t.rows[idx][pos] = v
		}
		t.count += len(res.Rows)
		switch res.Status {
		case WalkComplete:
			empty = false
		case WalkEmpty:
		case WalkTruncated:
			t.status = SectionTruncated
			empty = false
		case WalkFailed:
			fs := failedSection(res.Err, 0)
			t.status, t.err = fs.Status, res.Err
			return t
		}
	}
	if empty && t.status == SectionComplete {
		t.status = SectionEmpty
	}
	return t
}

func sortedIndexes[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, _ := ParseOID(keys[i])
		b, _ := ParseOID(keys[j])
		return a.Compare(b) < 0
	})
	return keys
}

func singleIndex(idx string) (int, bool) {
	n, err := strconv.ParseInt(idx, 10, 32)
	if err != nil || n <= 0 {
		return 0, false
	}
	return int(n), true
}

func intOf(v Varbind) (int, bool) {
	n, isInt := v.AsInt()
	if !isInt || n < -1<<31 || n > 1<<32-1 {
		return 0, false
	}
	return int(n), true
}

func strOf(v Varbind) string {
	s, _ := v.AsString()
	return s
}

func (c Collector) finish(r *Report, name string, t table, rows, parseErrors int) {
	sec := Section{Status: t.status, Rows: rows, ParseErrors: parseErrors}
	if t.err != nil {
		sec.Error = t.err.Category
	}
	if parseErrors > 0 && (sec.Status == SectionComplete || sec.Status == SectionEmpty) {
		sec.Status = SectionParseError
	}
	r.Sections[name] = sec
}

// probe answers whether a section's anchor object exists. ok=false means
// the probe itself failed (the section takes that failure).
func probe(ctx context.Context, s *Session, oids ...OID) (map[string]Varbind, bool, *Error) {
	vals, err := s.Get(ctx, oids)
	if err != nil {
		return nil, false, classify(ctx, err)
	}
	for _, o := range oids {
		if !vals[o.String()].Exists() {
			return vals, false, nil
		}
	}
	return vals, true, nil
}

func (c Collector) ifmib(ctx context.Context, s *Session, r *Report) {
	if r.System.IfNumber < 0 {
		r.Sections[CapIfMIB] = Section{Status: SectionUnsupported}
		return
	}
	t := walkColumns(ctx, s, 0, oidIfDescr, oidIfType, oidIfAdminStatus, oidIfOperStatus, oidIfName, oidIfAlias)
	bad := 0
	for _, idx := range sortedIndexes(t.rows) {
		row := t.rows[idx]
		ifIndex, ok := singleIndex(idx)
		if !ok {
			bad++
			continue
		}
		itf := IfRow{IfIndex: ifIndex, Descr: strOf(row[0]), Alias: strOf(row[5])}
		itf.Name = strOf(row[4])
		if itf.Name == "" {
			itf.Name = itf.Descr
		}
		itf.Type, _ = intOf(row[1])
		itf.AdminStatus, _ = intOf(row[2])
		itf.OperStatus, _ = intOf(row[3])
		if itf.Name == "" || len(itf.Name) > 128 {
			bad++
			continue
		}
		r.Interfaces = append(r.Interfaces, itf)
	}
	c.finish(r, CapIfMIB, t, len(r.Interfaces), bad)
}

// lag resolves each port's aggregate from dot3ad, PAgP and ifStack. When
// the sources name different parents the port gets none (evidence gap).
func (c Collector) lag(ctx context.Context, s *Session, r *Report) {
	isLAG := map[int]bool{}
	for _, itf := range r.Interfaces {
		isLAG[itf.IfIndex] = identity.ClassifyPort(itf.Type, itf.Name) == identity.PortLAG
	}
	t := walkColumns(ctx, s, 0, oidDot3adAttachedAggID, oidPagpGroupIfIndex)
	st := walkColumns(ctx, s, 0, oidIfStackStatus)
	if st.status != SectionComplete && st.status != SectionEmpty {
		t.status, t.err = worst(t.status, st.status), firstErr(t.err, st.err)
	}
	cands := map[int]map[int]bool{}
	add := func(port, parent int) {
		if parent <= 0 || parent == port || !isLAG[parent] {
			return
		}
		if cands[port] == nil {
			cands[port] = map[int]bool{}
		}
		cands[port][parent] = true
	}
	bad := 0
	for idx, row := range t.rows {
		port, ok := singleIndex(idx)
		if !ok {
			bad++
			continue
		}
		for _, pos := range []int{0, 1} {
			if n, ok := intOf(row[pos]); ok {
				add(port, n)
			}
		}
	}
	for idx, row := range st.rows {
		o, _ := ParseOID(idx)
		if len(o) != 2 {
			bad++
			continue
		}
		// ifStackStatus active(1): higher layer o[0] over lower layer o[1].
		if n, ok := intOf(row[0]); ok && n == 1 {
			add(int(o[1]), int(o[0]))
		}
	}
	resolved := 0
	for i := range r.Interfaces {
		set := cands[r.Interfaces[i].IfIndex]
		if len(set) == 1 {
			for p := range set {
				r.Interfaces[i].LagParent = p
			}
			resolved++
		} else if len(set) > 1 {
			bad++ // conflicting LAG evidence: no parent is claimed
		}
	}
	c.finish(r, CapLAG, t, resolved, bad)
}

func worst(a, b string) string {
	rank := map[string]int{SectionComplete: 0, SectionEmpty: 0, SectionTruncated: 1, SectionParseError: 1, SectionError: 2, SectionTimeout: 3}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

func firstErr(a, b *Error) *Error {
	if a != nil {
		return a
	}
	return b
}

func (c Collector) entity(ctx context.Context, s *Session, r *Report) {
	if _, ok, err := probe(ctx, s, oidEntLastChangeTime); err != nil {
		r.Sections[CapEntity] = failedSection(err, 0)
		return
	} else if !ok {
		r.Sections[CapEntity] = Section{Status: SectionUnsupported}
		return
	}
	t := walkColumns(ctx, s, 0, oidEntPhysicalDescr, oidEntPhysicalContained, oidEntPhysicalClass, oidEntPhysicalRelPos,
		oidEntPhysicalName, oidEntPhysicalSerial, oidEntPhysicalModel)
	bad := 0
	for _, idx := range sortedIndexes(t.rows) {
		row := t.rows[idx]
		n, ok := singleIndex(idx)
		cls, okc := intOf(row[2])
		if !ok || !okc {
			bad++
			continue
		}
		e := EntityRow{Index: n, Class: cls, Descr: strOf(row[0]), Name: strOf(row[4]), Serial: strOf(row[5]), Model: strOf(row[6])}
		e.ContainedIn, _ = intOf(row[1])
		e.RelPos, _ = intOf(row[3])
		r.Entities = append(r.Entities, e)
	}
	c.finish(r, CapEntity, t, len(r.Entities), bad)
	c.entityAliases(ctx, s, r)
}

// entityAliases reads the port entity → ifIndex alias mapping (B1-R05).
// Its status is kept apart from the ENTITY section: the mapping is
// optional evidence, and without a complete one no interface is placed on
// hardware.
func (c Collector) entityAliases(ctx context.Context, s *Session, r *Report) {
	if !r.Sections[CapEntity].Usable() {
		return
	}
	t := walkColumns(ctx, s, 0, oidEntAliasMapping)
	r.EntityAliasStatus = t.status
	prefix := oidIfIndexColumn.String() + "."
	for _, idx := range sortedIndexes(t.rows) {
		o, _ := ParseOID(idx)
		v := t.rows[idx][0]
		if len(o) != 2 || v.Kind != KindOID || !strings.HasPrefix(v.Text, prefix) {
			continue // not an interface alias (other MIB targets are legal)
		}
		n, err := strconv.Atoi(strings.TrimPrefix(v.Text, prefix))
		if err != nil || n <= 0 || o[0] == 0 || o[0] > 1<<31-1 {
			if r.EntityAliasStatus == SectionComplete {
				r.EntityAliasStatus = SectionParseError
			}
			continue
		}
		r.EntityAliases = append(r.EntityAliases, EntityAlias{Physical: int(o[0]), IfIndex: n})
	}
}

func (c Collector) stackwise(ctx context.Context, s *Session, r *Report) {
	if _, ok, err := probe(ctx, s, oidCswRingRedundant); err != nil {
		r.Sections[CapStackWise] = failedSection(err, 0)
		return
	} else if !ok {
		r.Sections[CapStackWise] = Section{Status: SectionUnsupported}
		return
	}
	t := walkColumns(ctx, s, 0, oidCswSwitchNumCurrent, oidCswSwitchRole, oidCswSwitchState)
	bad := 0
	for _, idx := range sortedIndexes(t.rows) {
		row := t.rows[idx]
		ent, ok := singleIndex(idx)
		num, okn := intOf(row[0])
		role, okr := intOf(row[1])
		if !ok || !okn || !okr || num <= 0 || num > 16 {
			bad++
			continue
		}
		state, _ := intOf(row[2])
		r.Stack = append(r.Stack, StackMember{EntPhysicalIndex: ent, Number: num, Role: role, State: state})
	}
	c.finish(r, CapStackWise, t, len(r.Stack), bad)
}

func macText(b []byte) string {
	if len(b) != 6 {
		return ""
	}
	h := hex.EncodeToString(b)
	return h[0:2] + ":" + h[2:4] + ":" + h[4:6] + ":" + h[6:8] + ":" + h[8:10] + ":" + h[10:12]
}

func (c Collector) lldp(ctx context.Context, s *Session, r *Report) {
	vals, ok, err := probe(ctx, s, oidLldpLocChassisSubtype, oidLldpLocChassisID)
	if err != nil {
		r.Sections[CapLLDP] = failedSection(err, 0)
		return
	}
	if !ok {
		r.Sections[CapLLDP] = Section{Status: SectionUnsupported}
		return
	}
	sub, _ := intOf(vals[oidLldpLocChassisSubtype.String()])
	r.LocalChassis.Subtype = sub
	if raw := vals[oidLldpLocChassisID.String()]; raw.Kind == KindOctets {
		if sub == 4 {
			r.LocalChassis.ID = macText(raw.Bytes)
		} else {
			r.LocalChassis.ID = printable(raw.Bytes)
		}
	}
	loc := walkColumns(ctx, s, 0, oidLldpLocPortIDSubtype, oidLldpLocPortID, oidLldpLocPortDesc)
	rem := walkColumns(ctx, s, c.MaxNeighbors, oidLldpRemChassisSubtype, oidLldpRemChassisID, oidLldpRemPortIDSubtype,
		oidLldpRemPortID, oidLldpRemPortDesc, oidLldpRemSysName)
	status, terr := rem.status, firstErr(rem.err, loc.err)
	if loc.status != SectionComplete && loc.status != SectionEmpty {
		status = worst(status, loc.status)
	}
	bad := 0
	for _, idx := range sortedIndexes(rem.rows) {
		row := rem.rows[idx]
		o, _ := ParseOID(idx)
		// index: lldpRemTimeMark.lldpRemLocalPortNum.lldpRemIndex
		if len(o) != 3 || o[1] == 0 {
			bad++
			continue
		}
		n := LLDPNeighbor{LocalPortNum: int(o[1])}
		n.ChassisIDSubtype, _ = intOf(row[0])
		n.PortIDSubtype, _ = intOf(row[2])
		if v, ok := row[1]; ok && v.Kind == KindOctets {
			if n.ChassisIDSubtype == 4 {
				n.ChassisID = macText(v.Bytes)
			} else {
				n.ChassisID = printable(v.Bytes)
			}
		}
		if v, ok := row[3]; ok && v.Kind == KindOctets {
			if n.PortIDSubtype == 3 {
				n.PortID = macText(v.Bytes)
			} else {
				n.PortID = printable(v.Bytes)
			}
		}
		n.PortDesc, n.SysName = strOf(row[4]), strOf(row[5])
		if lp := loc.rows[strconv.Itoa(n.LocalPortNum)]; lp != nil {
			n.LocalPortID, n.LocalPortDesc = strOf(lp[1]), strOf(lp[2])
		}
		if n.ChassisID == "" || (n.PortID == "" && n.PortDesc == "") {
			bad++
			continue
		}
		r.LLDP = append(r.LLDP, n)
	}
	c.finish(r, CapLLDP, table{status: status, err: terr}, len(r.LLDP), bad)
}

func (c Collector) cdp(ctx context.Context, s *Session, r *Report) {
	if _, ok, err := probe(ctx, s, oidCdpGlobalRun); err != nil {
		r.Sections[CapCDP] = failedSection(err, 0)
		return
	} else if !ok {
		r.Sections[CapCDP] = Section{Status: SectionUnsupported}
		return
	}
	t := walkColumns(ctx, s, c.MaxNeighbors, oidCdpCacheAddress, oidCdpCacheDeviceID, oidCdpCacheDevicePort)
	bad := 0
	for _, idx := range sortedIndexes(t.rows) {
		row := t.rows[idx]
		o, _ := ParseOID(idx)
		if len(o) != 2 || o[0] == 0 {
			bad++
			continue
		}
		n := CDPNeighbor{LocalIfIndex: int(o[0]), DeviceID: strOf(row[1]), DevicePort: strOf(row[2])}
		if v, ok := row[0]; ok && v.Kind == KindOctets && len(v.Bytes) == 4 {
			n.Address = fmt.Sprintf("%d.%d.%d.%d", v.Bytes[0], v.Bytes[1], v.Bytes[2], v.Bytes[3])
		}
		if n.DeviceID == "" {
			bad++
			continue
		}
		r.CDP = append(r.CDP, n)
	}
	c.finish(r, CapCDP, t, len(r.CDP), bad)
}

// fdb reads learned entries: Q-BRIDGE first, BRIDGE when Q-BRIDGE is
// empty. Only status learned(3) entries count; bridge ports are mapped to
// ifIndex through dot1dBasePortIfIndex (unmapped ports are parse errors,
// never guessed).
func (c Collector) fdb(ctx context.Context, s *Session, r *Report) {
	if _, ok, err := probe(ctx, s, oidDot1dBaseNumPorts); err != nil {
		r.Sections[CapFDB] = failedSection(err, 0)
		return
	} else if !ok {
		r.Sections[CapFDB] = Section{Status: SectionUnsupported}
		return
	}
	ports := walkColumns(ctx, s, 0, oidDot1dBasePortIfIndex)
	if ports.status != SectionComplete && ports.status != SectionEmpty {
		c.finish(r, CapFDB, ports, 0, 0)
		return
	}
	bridge := map[int]int{}
	for idx, row := range ports.rows {
		if bp, ok := singleIndex(idx); ok {
			if n, ok := intOf(row[0]); ok && n > 0 {
				bridge[bp] = n
			}
		}
	}
	maxRows := c.MaxFDBRows
	q := walkColumns(ctx, s, maxRows, oidDot1qTpFdbPort, oidDot1qTpFdbStatus)
	qbridge := true
	if q.status == SectionEmpty {
		q = walkColumns(ctx, s, maxRows, oidDot1dTpFdbPort, oidDot1dTpFdbStatus)
		qbridge = false
	}
	bad := 0
	for _, idx := range sortedIndexes(q.rows) {
		row := q.rows[idx]
		o, _ := ParseOID(idx)
		var fid int
		var macPart OID
		switch {
		case qbridge && len(o) == 7:
			fid, macPart = int(o[0]), o[1:]
		case !qbridge && len(o) == 6:
			macPart = o
		default:
			bad++
			continue
		}
		mac := make([]byte, 6)
		valid := true
		for i, b := range macPart {
			if b > 255 {
				valid = false
			}
			mac[i] = byte(b)
		}
		bp, okp := intOf(row[0])
		status, oks := intOf(row[1])
		if !valid || !okp {
			bad++
			continue
		}
		// Only an entry whose status column says learned(3) is a learned
		// MAC (B1-R02); a missing, unreadable or other status (other,
		// invalid, self, mgmt) is never taken for one.
		if !oks {
			r.FDBStatusMissing++
			continue
		}
		if status != 3 {
			r.FDBNotLearned++
			continue
		}
		ifIndex, mapped := bridge[bp]
		if !mapped {
			bad++
			continue
		}
		r.FDB = append(r.FDB, FDBEntry{MAC: macText(mac), FDBID: fid, IfIndex: ifIndex})
	}
	c.finish(r, CapFDB, q, len(r.FDB), bad)
}

// ParseCapabilities validates a capability list.
func ParseCapabilities(list []string) (map[string]bool, error) {
	out := map[string]bool{CapSystem: true}
	for _, c := range list {
		c = strings.TrimSpace(c)
		if !KnownCapabilities[c] {
			return nil, fmt.Errorf("unknown capability %q", c)
		}
		out[c] = true
	}
	if out[CapLAG] && !out[CapIfMIB] {
		return nil, fmt.Errorf("capability lag needs ifmib")
	}
	return out, nil
}
