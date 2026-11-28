package config

import "testing"

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(env(map[string]string{"SYNCER_PUBLIC_URL": "https://saves.example.com/"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.PublicURL != "https://saves.example.com" || c.DataDir != "/data" || c.Listen != ":8080" {
		t.Fatalf("unexpected config %+v", c)
	}
}

func TestLoadOverrides(t *testing.T) {
	c, err := Load(env(map[string]string{
		"SYNCER_PUBLIC_URL": "http://localhost:8080",
		"SYNCER_DATA":       "./data",
		"SYNCER_LISTEN":     "127.0.0.1:9000",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.DataDir != "./data" || c.Listen != "127.0.0.1:9000" {
		t.Fatalf("unexpected config %+v", c)
	}
}

func TestPublicURLRejected(t *testing.T) {
	for _, v := range []string{"", "  ", "saves.example.com", "ftp://saves.example.com", "https://", "https://a.example/sub", "https://a.example/?x=1", "https://u:p@a.example", "://bad"} {
		if _, err := Load(env(map[string]string{"SYNCER_PUBLIC_URL": v})); err == nil {
			t.Errorf("SYNCER_PUBLIC_URL=%q was accepted", v)
		}
	}
	if _, err := Load(env(nil)); err == nil {
		t.Error("a missing SYNCER_PUBLIC_URL was accepted")
	}
}

func TestSetupToken(t *testing.T) {
	base := map[string]string{"SYNCER_PUBLIC_URL": "https://saves.example.com"}
	c, err := Load(env(base))
	if err != nil || c.SetupToken != "" {
		t.Fatalf("no SYNCER_SETUP_TOKEN: %+v, %v", c, err)
	}
	base["SYNCER_SETUP_TOKEN"] = "short"
	if _, err := Load(env(base)); err == nil {
		t.Error("a short SYNCER_SETUP_TOKEN was accepted")
	}
	base["SYNCER_SETUP_TOKEN"] = "a-long-enough-setup-token"
	if c, err := Load(env(base)); err != nil || c.SetupToken != "a-long-enough-setup-token" {
		t.Fatalf("got %+v, %v", c, err)
	}
}

func TestLoadMinFree(t *testing.T) {
	base := map[string]string{"SYNCER_PUBLIC_URL": "https://saves.example.com"}
	c, err := Load(env(base))
	if err != nil || c.MinFreeBytes != 2<<30 {
		t.Fatalf("default: %d, %v", c.MinFreeBytes, err)
	}
	base["SYNCER_MIN_FREE_GIB"] = "0.5"
	if c, err = Load(env(base)); err != nil || c.MinFreeBytes != 1<<29 {
		t.Fatalf("0.5: %d, %v", c.MinFreeBytes, err)
	}
	for _, bad := range []string{"-1", "lots", "NaN"} {
		base["SYNCER_MIN_FREE_GIB"] = bad
		if _, err := Load(env(base)); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestLoadScrubMBPS(t *testing.T) {
	base := map[string]string{"SYNCER_PUBLIC_URL": "https://saves.example.com"}
	c, err := Load(env(base))
	if err != nil || c.ScrubMBPS != 50 {
		t.Fatalf("default: %d, %v", c.ScrubMBPS, err)
	}
	base["SYNCER_SCRUB_MBPS"] = "200"
	if c, err = Load(env(base)); err != nil || c.ScrubMBPS != 200 {
		t.Fatalf("200: %d, %v", c.ScrubMBPS, err)
	}
	for _, bad := range []string{"0", "-5", "1.5", "fast"} {
		base["SYNCER_SCRUB_MBPS"] = bad
		if _, err := Load(env(base)); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
