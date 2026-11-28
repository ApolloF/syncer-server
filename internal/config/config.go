// Package config reads the server's settings from the environment.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// Config holds the settings the skeleton needs; later tasks add the rest.
type Config struct {
	PublicURL  string
	DataDir    string
	Listen     string
	SetupToken string // SYNCER_SETUP_TOKEN; empty: the server makes one
	// MinFreeBytes is SYNCER_MIN_FREE_GIB (default 2): below this much free
	// disk every upload is refused.
	MinFreeBytes int64
	// ScrubMBPS is SYNCER_SCRUB_MBPS (default 50): the scrub reads at most
	// this many megabytes per second.
	ScrubMBPS int
}

const (
	defaultMinFreeGiB = 2
	defaultScrubMBPS  = 50
)

// minSetupToken is the shortest SYNCER_SETUP_TOKEN accepted: setup is the
// one way to become admin without a password.
const minSetupToken = 20

// Load builds a Config from a lookup function such as os.LookupEnv.
func Load(lookup func(string) (string, bool)) (Config, error) {
	get := func(key, def string) string {
		if v, ok := lookup(key); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		return def
	}
	c := Config{
		PublicURL:  get("SYNCER_PUBLIC_URL", ""),
		DataDir:    get("SYNCER_DATA", "/data"),
		Listen:     get("SYNCER_LISTEN", ":8080"),
		SetupToken: get("SYNCER_SETUP_TOKEN", ""),
	}
	if err := checkPublicURL(c.PublicURL); err != nil {
		return Config{}, err
	}
	gib, err := strconv.ParseFloat(get("SYNCER_MIN_FREE_GIB", strconv.Itoa(defaultMinFreeGiB)), 64)
	if err != nil || !(gib >= 0 && gib <= 1<<20) {
		return Config{}, errors.New("SYNCER_MIN_FREE_GIB is not a number of GiB, like 2")
	}
	c.MinFreeBytes = int64(gib * (1 << 30))
	mbps, err := strconv.Atoi(get("SYNCER_SCRUB_MBPS", strconv.Itoa(defaultScrubMBPS)))
	if err != nil || mbps < 1 || mbps > 100_000 {
		return Config{}, errors.New("SYNCER_SCRUB_MBPS is not a whole number of megabytes per second, like 50")
	}
	c.ScrubMBPS = mbps
	if c.SetupToken != "" && len(c.SetupToken) < minSetupToken {
		return Config{}, fmt.Errorf("SYNCER_SETUP_TOKEN is too short: use at least %d characters, or leave it unset and the server prints one", minSetupToken)
	}
	c.PublicURL = strings.TrimSuffix(c.PublicURL, "/")
	return c, nil
}

func checkPublicURL(raw string) error {
	if raw == "" {
		return errors.New("SYNCER_PUBLIC_URL is not set: use the address people reach this server at, like https://saves.example.com")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return fmt.Errorf("SYNCER_PUBLIC_URL %q is not a URL: use http:// or https:// and a host name, like https://saves.example.com", raw)
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return fmt.Errorf("SYNCER_PUBLIC_URL %q must be a host name without a path: sub-paths are not supported", raw)
	}
	return nil
}
