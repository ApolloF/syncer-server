// Package config reads the server's settings from the environment.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// Config holds the settings the skeleton needs; later tasks add the rest.
type Config struct {
	PublicURL string
	DataDir   string
	Listen    string
}

// Load builds a Config from a lookup function such as os.LookupEnv.
func Load(lookup func(string) (string, bool)) (Config, error) {
	get := func(key, def string) string {
		if v, ok := lookup(key); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		return def
	}
	c := Config{
		PublicURL: get("SYNCER_PUBLIC_URL", ""),
		DataDir:   get("SYNCER_DATA", "/data"),
		Listen:    get("SYNCER_LISTEN", ":8080"),
	}
	if err := checkPublicURL(c.PublicURL); err != nil {
		return Config{}, err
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
