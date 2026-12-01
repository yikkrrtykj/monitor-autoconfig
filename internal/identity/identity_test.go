package identity

import (
	"testing"
	"time"
)

func TestNormalizePortName(t *testing.T) {
	cases := map[string]string{
		"Gi1/0/1": "gigabitethernet1/0/1", "GigabitEthernet1/0/1": "gigabitethernet1/0/1",
		"Te1/1/1": "tengigabitethernet1/1/1", "TenGigE0/0/0/1": "tengigabitethernet0/0/0/1",
		"Po11": "port-channel11", "Port-channel11": "port-channel11", "Vlan40": "vlan40", "vl40": "vlan40",
		"gi1": "gigabitethernet1", "Ethernet 1": "ethernet1", "  ": "", "mgmt0": "mgmt0",
		"Tw1/0/1": "twogigabitethernet1/0/1", "Twe1/0/1": "twentyfivegigabitethernet1/0/1",
	}
	for in, want := range cases {
		if got := NormalizePortName(in); got != want {
			t.Errorf("%q -> %q want %q", in, got, want)
		}
	}
}

func TestClassifyPort(t *testing.T) {
	cases := []struct {
		ifType int
		name   string
		want   string
	}{{6, "Gi1/0/1", PortPhysical}, {161, "Po1", PortLAG}, {0, "Port-channel2", PortLAG}, {53, "Vlan40", PortLogical},
		{131, "tunnel1", PortLogical}, {0, "Vlan20", PortLogical}, {0, "mystery", PortUnknown}, {24, "Lo0", PortLogical}}
	for _, c := range cases {
		if got := ClassifyPort(c.ifType, c.name); got != c.want {
			t.Errorf("%d %s -> %s want %s", c.ifType, c.name, got, c.want)
		}
	}
}

func TestStrongKeys(t *testing.T) {
	o := Observation{Vendor: "Cisco", Serial: " foc1234x5yz ", ChassisID: "02-00-5E-00-00-01", ChassisVerified: true, ChassisIDSubtype: "mac"}
	keys := o.StrongKeys()
	if len(keys) != 2 || keys[0] != (Key{KindSerial, "cisco", "FOC1234X5YZ"}) || keys[1] != (Key{KindChassisID, "", "02:00:5e:00:00:01"}) {
		t.Fatalf("keys %+v", keys)
	}
	for _, bad := range []Observation{
		{Serial: "FOC1234X5YZ"},                                                            // no vendor scope
		{Vendor: "cisco", Serial: "0000000"},                                               // repeated character
		{ChassisID: "01:00:5e:00:00:01", ChassisVerified: true},                            // multicast
		{ChassisID: "ff:ff:ff:ff:ff:ff", ChassisVerified: true},                            // broadcast
		{ChassisID: "00:11:22:33:44:55", ChassisVerified: false},                           // unverified
		{ChassisID: "00:11:22:33:44:55", ChassisVerified: true},                            // subtype not reported as mac
		{ChassisID: "00:11:22:33:44:55", ChassisVerified: true, ChassisIDSubtype: "local"}, // locally assigned id
	} {
		if keys := bad.StrongKeys(); len(keys) != 0 {
			t.Errorf("%+v produced %+v", bad, keys)
		}
	}
}

func TestResolveDecisionTable(t *testing.T) {
	serial := Key{KindSerial, "cisco", "FOC1"}
	obs := Observation{Vendor: "cisco", Serial: "FOC1", ManagementAddress: "192.0.2.1", ObservedAt: time.Now()}
	weak := Observation{ManagementAddress: "192.0.2.1", Hostname: "x"}
	verified := Candidate{DeviceID: "d1", IdentityState: "verified", StrongKeys: []Key{serial}}
	other := Candidate{DeviceID: "d2", IdentityState: "verified", StrongKeys: []Key{{KindSerial, "cisco", "FOC2"}}}
	provisional := Candidate{DeviceID: "p1", IdentityState: "provisional"}
	cases := []struct {
		name string
		obs  Observation
		view View
		want Action
	}{
		{"new strong", obs, View{}, ActionCreate},
		{"strong match", obs, View{ByStrongKey: map[Key][]string{serial: {"d1"}}, Devices: map[string]Candidate{"d1": verified}}, ActionAttach},
		{"conflict device", obs, View{ByStrongKey: map[Key][]string{serial: {"d1"}}, Devices: map[string]Candidate{"d1": {DeviceID: "d1", IdentityState: "conflict"}}}, ActionReview},
		{"reused address", obs, View{AddressHolder: "d2", Devices: map[string]Candidate{"d2": other}}, ActionCreate},
		{"provisional address", obs, View{AddressHolder: "p1", Devices: map[string]Candidate{"p1": provisional}}, ActionReview},
		{"weak address", weak, View{AddressHolder: "d1", Devices: map[string]Candidate{"d1": verified}}, ActionReview},
		{"weak hostname", weak, View{HostnameMatch: []string{"d1"}, Devices: map[string]Candidate{"d1": verified}}, ActionReview},
		{"weak new", weak, View{}, ActionCreate},
	}
	for _, c := range cases {
		if got := Resolve(c.obs, c.view).Action; got != c.want {
			t.Errorf("%s: %s want %s", c.name, got, c.want)
		}
	}
	if d := Resolve(weak, View{}); d.IdentityState != "provisional" {
		t.Fatalf("weak-only create must be provisional: %+v", d)
	}
}

func TestValidateRejectsMalformedObservations(t *testing.T) {
	base := Observation{ObservedAt: time.Now(), Source: "s", ManagementAddress: "192.0.2.1", BootEpoch: "b", Kind: "switch", Role: "core"}
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
	mutations := []func(*Observation){
		func(o *Observation) { o.ManagementAddress = "core-1" },
		func(o *Observation) { o.Kind = "toaster" },
		func(o *Observation) { o.Role = "" },
		func(o *Observation) { o.BootEpoch = "" },
		func(o *Observation) { o.Interfaces = []Interface{{IfIndex: 0, Name: "x"}} },
		func(o *Observation) { o.Interfaces = make([]Interface, 5000) },
	}
	for i, mutate := range mutations {
		o := base
		mutate(&o)
		if o.Validate() == nil {
			t.Errorf("mutation %d accepted", i)
		}
	}
}
