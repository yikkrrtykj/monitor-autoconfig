package identity

import (
	"regexp"
	"strconv"
	"strings"
)

// VendorRegistryVersion versions the canonical vendor table. Changing an
// alias or enterprise mapping is a reviewed contract change (DATA-MODEL).
const VendorRegistryVersion = 1

// enterpriseVendor maps IANA private enterprise numbers (the arc after
// 1.3.6.1.4.1 in sysObjectID) to canonical vendor identifiers.
var enterpriseVendor = map[int]string{
	9: "cisco", 28557: "hillstone", 41112: "ubiquiti", 2011: "huawei", 25506: "h3c",
	2636: "juniper", 14823: "aruba", 11: "hpe", 4881: "ruijie", 12356: "fortinet",
	25461: "paloalto", 14988: "mikrotik", 11863: "tplink", 674: "dell", 6027: "dell",
}

// vendorAliases maps exact, case-insensitive vendor strings to canonical
// identifiers. There is deliberately no fuzzy matching: an unknown string
// never becomes an identity scope.
var vendorAliases = map[string]string{
	"cisco": "cisco", "cisco systems": "cisco", "cisco systems, inc.": "cisco", "cisco systems inc": "cisco",
	"cisco systems inc.": "cisco", "ciscosystems": "cisco",
	"hillstone": "hillstone", "hillstone networks": "hillstone", "hillstone networks inc.": "hillstone",
	"ubiquiti": "ubiquiti", "ubiquiti inc.": "ubiquiti", "ubiquiti networks": "ubiquiti", "ubnt": "ubiquiti",
	"huawei": "huawei", "huawei technologies": "huawei", "huawei technologies co., ltd.": "huawei",
	"h3c": "h3c", "new h3c technologies": "h3c",
	"juniper": "juniper", "juniper networks": "juniper", "juniper networks, inc.": "juniper",
	"aruba": "aruba", "aruba networks": "aruba", "hpe": "hpe", "hewlett packard enterprise": "hpe",
	"ruijie": "ruijie", "ruijie networks": "ruijie", "fortinet": "fortinet", "palo alto networks": "paloalto",
	"mikrotik": "mikrotik", "tp-link": "tplink", "dell": "dell",
}

var oidPattern = regexp.MustCompile(`^\.?1\.3\.6\.1\.4\.1\.(\d{1,9})(\.\d+)*$`)

// VendorFromOID returns the canonical vendor for a sysObjectID, or "".
func VendorFromOID(oid string) string {
	m := oidPattern.FindStringSubmatch(strings.TrimSpace(oid))
	if m == nil {
		return ""
	}
	enterprise, err := strconv.Atoi(m[1])
	if err != nil {
		return ""
	}
	return enterpriseVendor[enterprise]
}

// VendorFromText returns the canonical vendor for an exact alias, or "".
func VendorFromText(text string) string {
	return vendorAliases[strings.ToLower(strings.Join(strings.Fields(text), " "))]
}

// VendorResolution explains how the identity scope of a serial was derived.
type VendorResolution struct {
	Canonical string `json:"canonical,omitempty"`
	FromOID   string `json:"from_oid,omitempty"`
	FromText  string `json:"from_text,omitempty"`
	Conflict  bool   `json:"conflict,omitempty"`
}

// ResolveVendor derives the canonical vendor of an observation. sysObjectID
// and vendor text must agree when both are known; disagreement or an unknown
// vendor yields no canonical scope (the serial is then not identity).
func (o Observation) ResolveVendor() VendorResolution {
	r := VendorResolution{FromOID: VendorFromOID(o.SysObjectID), FromText: VendorFromText(o.Vendor)}
	switch {
	case r.FromOID != "" && r.FromText != "" && r.FromOID != r.FromText:
		r.Conflict = true
	case r.FromOID != "":
		r.Canonical = r.FromOID
	default:
		r.Canonical = r.FromText
	}
	return r
}

// LLDP chassis ID subtypes (IEEE 802.1AB). Only a MAC address chassis ID is
// a hardware identity; network addresses, interface names and locally
// assigned values are not.
const (
	ChassisSubtypeMAC            = "mac"
	ChassisSubtypeNetworkAddress = "network_address"
	ChassisSubtypeInterfaceName  = "interface_name"
	ChassisSubtypeLocal          = "local"
	ChassisSubtypeComponent      = "chassis_component"
)

var chassisSubtypes = map[string]bool{
	ChassisSubtypeMAC: true, ChassisSubtypeNetworkAddress: true, ChassisSubtypeInterfaceName: true,
	ChassisSubtypeLocal: true, ChassisSubtypeComponent: true,
}
