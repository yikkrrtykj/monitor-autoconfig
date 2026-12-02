package snmp

import (
	"errors"
	"strconv"
	"strings"
)

// OID is a parsed object identifier.
type OID []uint32

// maxOIDLen bounds parsed OIDs (RFC 2578 allows 128 sub-identifiers).
const maxOIDLen = 128

var errBadOID = errors.New("malformed OID")

// ParseOID parses a dotted OID, with or without the leading dot.
func ParseOID(s string) (OID, error) {
	s = strings.TrimPrefix(s, ".")
	if s == "" {
		return nil, errBadOID
	}
	parts := strings.Split(s, ".")
	if len(parts) > maxOIDLen {
		return nil, errBadOID
	}
	out := make(OID, len(parts))
	for i, p := range parts {
		v, err := strconv.ParseUint(p, 10, 32)
		if err != nil {
			return nil, errBadOID
		}
		out[i] = uint32(v)
	}
	return out, nil
}

func mustOID(s string) OID {
	o, err := ParseOID(s)
	if err != nil {
		panic(err)
	}
	return o
}

// String is the dotted form without a leading dot.
func (o OID) String() string {
	var b strings.Builder
	for i, v := range o {
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(strconv.FormatUint(uint64(v), 10))
	}
	return b.String()
}

// Compare orders OIDs lexicographically (the SNMP walk order).
func (o OID) Compare(p OID) int {
	for i := 0; i < len(o) && i < len(p); i++ {
		switch {
		case o[i] < p[i]:
			return -1
		case o[i] > p[i]:
			return 1
		}
	}
	switch {
	case len(o) < len(p):
		return -1
	case len(o) > len(p):
		return 1
	}
	return 0
}

// HasPrefix reports whether p is a (non-strict) prefix of o.
func (o OID) HasPrefix(p OID) bool {
	if len(p) > len(o) {
		return false
	}
	for i := range p {
		if o[i] != p[i] {
			return false
		}
	}
	return true
}

// Suffix returns the index part of o below root (o must have root as prefix).
func (o OID) Suffix(root OID) OID { return o[len(root):] }
