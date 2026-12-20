package ipserver

import (
	"net/netip"

	"git.lovemilk.top/lovemilk/ip-server/ipserver/upstream"
)

const (
	// https://en.wikipedia.org/wiki/ISO_3166-1_alpha-2#User-assigned_code_elements
	ISOCODE_UNKNOWN upstream.ISOCode = "XX"
)

// ISOCode returns the ISO 3166-1 alpha-2 country code for addr, or `ISOCODE_UNKNOWN` when
// the address is unknown.
type GeoResolver func(addr netip.Addr) upstream.ISOCode

// IPAddr is an IP address exposed to rule expressions. It keeps every
// netip.Addr method (Is4, IsPrivate, IsLoopback, ...) and adds geo lookups:
//
//	pre-match:  src.IsPrivate() && src.InCIDR("10.0.0.0/8")
//	post-match: dst.ISOCode() == "IN" && dst.InCIDR("203.0.113.0/24")
type IPAddr struct {
	netip.Addr
	geo        GeoResolver
	regionCode string
	region     string
	city       string
}

func NewIPAddr(addr netip.Addr, geo GeoResolver) IPAddr {
	return IPAddr{Addr: addr, geo: geo}
}

// InCIDR reports whether this address belongs to cidr. Invalid prefixes never
// match, which keeps a typo in a rule from matching an unintended address.
func (this IPAddr) InCIDR(cidr string) bool {
	prefix, err := netip.ParsePrefix(cidr)
	return err == nil && this.Addr.IsValid() && prefix.Contains(this.Addr)
}

// ISOCode returns the ISO 3166-1 alpha-2 country code of the address, or `ISOCODE_UNKNOWN`
// when it is unknown or no resolver was provided.
func (this IPAddr) ISOCode() string {
	if this.geo == nil || !this.Addr.IsValid() {
		return ""
	}

	return string(this.geo(this.Addr))
}

// RegionCode returns the upstream region subdivision code when available.
// It is populated for post-match rule evaluation and is empty during pre-match.
func (this IPAddr) RegionCode() string { return this.regionCode }

// Region returns the normalized upstream subdivision name when available.
// It is populated for post-match rule evaluation and is empty during pre-match.
func (this IPAddr) Region() string { return this.region }

// City returns the upstream city name when available. It is populated for
// post-match rule evaluation and is empty during pre-match.
func (this IPAddr) City() string { return this.city }
