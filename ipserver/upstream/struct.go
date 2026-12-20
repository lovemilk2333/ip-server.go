package upstream

import (
	"net/netip"
	"time"
)

type IPInfo struct {
	IP         *netip.Addr
	ISOCode    ISOCode // ISO 3166-1 alpha-2 country code.
	Region     string  // Upstream subdivision name or code, retained for display fallback.
	RegionCode string  // Upstream state, province, or other subdivision code.
	City       string
	ASN        uint32
	ISP        string
	ORG        string
	Lat        float64
	Lon        float64
	Timezone   *time.Location
}

type I18nIPinfo struct {
	Country string
	Region  string
	City    string
}
