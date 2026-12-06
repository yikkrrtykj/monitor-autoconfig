package snmp

// OIDs read by the collector. Every OID here is either read by V1 today
// (COLLECTION-SOURCE-MATRIX.md names the V1 file) or a standard MIB object
// (IETF ENTITY/LLDP/BRIDGE); vendor objects are limited to the Cisco
// objects V1 already reads. Nothing here is guessed.
var (
	// SNMPv2-MIB / IF-MIB scalars.
	oidSysDescr    = mustOID("1.3.6.1.2.1.1.1.0")
	oidSysObjectID = mustOID("1.3.6.1.2.1.1.2.0")
	oidSysUpTime   = mustOID("1.3.6.1.2.1.1.3.0")
	oidSysName     = mustOID("1.3.6.1.2.1.1.5.0")
	oidIfNumber    = mustOID("1.3.6.1.2.1.2.1.0")

	// IF-MIB columns (index ifIndex).
	oidIfDescr       = mustOID("1.3.6.1.2.1.2.2.1.2")
	oidIfType        = mustOID("1.3.6.1.2.1.2.2.1.3")
	oidIfAdminStatus = mustOID("1.3.6.1.2.1.2.2.1.7")
	oidIfOperStatus  = mustOID("1.3.6.1.2.1.2.2.1.8")
	oidIfName        = mustOID("1.3.6.1.2.1.31.1.1.1.1")
	oidIfAlias       = mustOID("1.3.6.1.2.1.31.1.1.1.18")

	// LAG evidence (V1 if_stack module, lag_ownership.py).
	oidIfStackStatus        = mustOID("1.3.6.1.2.1.31.1.2.1.3")          // index higher.lower
	oidDot3adAttachedAggID  = mustOID("1.2.840.10006.300.43.1.2.1.1.13") // index port ifIndex
	oidPagpGroupIfIndex     = mustOID("1.3.6.1.4.1.9.9.98.1.1.1.1.8")    // index port ifIndex
	oidEntLastChangeTime    = mustOID("1.3.6.1.2.1.47.1.4.1.0")
	oidEntPhysicalDescr     = mustOID("1.3.6.1.2.1.47.1.1.1.1.2")
	oidEntPhysicalContained = mustOID("1.3.6.1.2.1.47.1.1.1.1.4")
	oidEntPhysicalClass     = mustOID("1.3.6.1.2.1.47.1.1.1.1.5")
	oidEntPhysicalRelPos    = mustOID("1.3.6.1.2.1.47.1.1.1.1.6")
	oidEntPhysicalName      = mustOID("1.3.6.1.2.1.47.1.1.1.1.7")
	oidEntPhysicalSerial    = mustOID("1.3.6.1.2.1.47.1.1.1.1.11")
	oidEntPhysicalModel     = mustOID("1.3.6.1.2.1.47.1.1.1.1.13")
	// entAliasMappingIdentifier, index entPhysicalIndex.entLogicalIndexOrZero,
	// value the ifIndex instance OID (B1-R05).
	oidEntAliasMapping       = mustOID("1.3.6.1.2.1.47.1.3.2.1.2")
	oidIfIndexColumn         = mustOID("1.3.6.1.2.1.2.2.1.1")
	oidCswRingRedundant      = mustOID("1.3.6.1.4.1.9.9.500.1.1.3.0")
	oidCswSwitchNumCurrent   = mustOID("1.3.6.1.4.1.9.9.500.1.2.1.1.1")
	oidCswSwitchRole         = mustOID("1.3.6.1.4.1.9.9.500.1.2.1.1.3")
	oidCswSwitchState        = mustOID("1.3.6.1.4.1.9.9.500.1.2.1.1.6")
	oidLldpLocChassisSubtype = mustOID("1.0.8802.1.1.2.1.3.1.0")
	oidLldpLocChassisID      = mustOID("1.0.8802.1.1.2.1.3.2.0")
	oidLldpLocPortIDSubtype  = mustOID("1.0.8802.1.1.2.1.3.7.1.2")
	oidLldpLocPortID         = mustOID("1.0.8802.1.1.2.1.3.7.1.3")
	oidLldpLocPortDesc       = mustOID("1.0.8802.1.1.2.1.3.7.1.4")
	oidLldpRemChassisSubtype = mustOID("1.0.8802.1.1.2.1.4.1.1.4")
	oidLldpRemChassisID      = mustOID("1.0.8802.1.1.2.1.4.1.1.5")
	oidLldpRemPortIDSubtype  = mustOID("1.0.8802.1.1.2.1.4.1.1.6")
	oidLldpRemPortID         = mustOID("1.0.8802.1.1.2.1.4.1.1.7")
	oidLldpRemPortDesc       = mustOID("1.0.8802.1.1.2.1.4.1.1.8")
	oidLldpRemSysName        = mustOID("1.0.8802.1.1.2.1.4.1.1.9")
	oidCdpGlobalRun          = mustOID("1.3.6.1.4.1.9.9.23.1.3.1.0")
	oidCdpCacheAddress       = mustOID("1.3.6.1.4.1.9.9.23.1.2.1.1.4")
	oidCdpCacheDeviceID      = mustOID("1.3.6.1.4.1.9.9.23.1.2.1.1.6")
	oidCdpCacheDevicePort    = mustOID("1.3.6.1.4.1.9.9.23.1.2.1.1.7")
	oidDot1dBaseNumPorts     = mustOID("1.3.6.1.2.1.17.1.2.0")
	oidDot1dBasePortIfIndex  = mustOID("1.3.6.1.2.1.17.1.4.1.2")
	oidDot1qTpFdbPort        = mustOID("1.3.6.1.2.1.17.7.1.2.2.1.2") // index fdbId.mac
	oidDot1qTpFdbStatus      = mustOID("1.3.6.1.2.1.17.7.1.2.2.1.3")
	oidDot1dTpFdbPort        = mustOID("1.3.6.1.2.1.17.4.3.1.2") // index mac
	oidDot1dTpFdbStatus      = mustOID("1.3.6.1.2.1.17.4.3.1.3")

	// IP-MIB ARP / Neighbor tables (RFC 1213 ipNetToMedia / RFC 4293 ipNetToPhysical).
	oidIPNetToMediaPhysAddress    = mustOID("1.3.6.1.2.1.4.22.1.2") // index ifIndex.ip
	oidIPNetToMediaType           = mustOID("1.3.6.1.2.1.4.22.1.4") // 1=other,2=invalid,3=dynamic,4=static
	oidIPNetToPhysicalPhysAddress = mustOID("1.3.6.1.2.1.4.35.1.4") // index ifIndex.addrType.addrLen.ip
	oidIPNetToPhysicalType        = mustOID("1.3.6.1.2.1.4.35.1.6")
)

// Capabilities a target can be configured with. "system" is implied.
const (
	CapSystem    = "system"
	CapIfMIB     = "ifmib"
	CapLAG       = "lag"
	CapEntity    = "entity"
	CapStackWise = "stackwise"
	CapLLDP      = "lldp"
	CapCDP       = "cdp"
	CapFDB       = "fdb"
	CapARP       = "arp"
)

// KnownCapabilities is the closed capability set.
var KnownCapabilities = map[string]bool{CapSystem: true, CapIfMIB: true, CapLAG: true, CapEntity: true,
	CapStackWise: true, CapLLDP: true, CapCDP: true, CapFDB: true, CapARP: true}

// entPhysicalClass values (ENTITY-MIB PhysicalClass).
const (
	entClassChassis = 3
	entClassModule  = 9
	entClassStack   = 11
)
