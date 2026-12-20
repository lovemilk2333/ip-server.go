package upstream

import (
	"net/http"
	"time"
)

// Register describes an upstream API implementation. Name is the identifier
// used to select it in configuration; Config is the provider-specific config
// schema (with defaults populated) that user configuration is validated and
// decoded into before Init is called.
type Register struct {
	Name   string
	Config any
}

type IPAPI interface {
	// Register returns the provider identifier and its config schema.
	Register() Register
	// Init applies a config value validated against the schema returned by
	// Register. Passing the schema itself or nil applies the defaults.
	Init(config any) error
	// get limit state (`true` is available for `t` time) and next req time
	Limit(t time.Time) (bool, time.Time)
	// request and fill IPInfo
	Fetch(c *http.Client, r *IPInfo) error
}
