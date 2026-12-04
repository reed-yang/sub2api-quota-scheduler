package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTemp(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadConfigDefaultsAndCeilings(t *testing.T) {
	p := writeTemp(t, `{"group_id":12,"accounts":[{"id":9,"name":"relay","kind":"relay"},{"id":1,"name":"my-sub","kind":"subscription","ceiling_percent":60,"fable_ceiling_percent":80,"enforce_ceiling":true}]}`)
	cfg, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != "shadow" || cfg.LookaheadHours != 72 || cfg.DefaultCeilingPercent != 95 || cfg.FableModelPattern != "claude-fable-*" || cfg.BaseURL != "http://127.0.0.1:8080" {
		t.Fatalf("defaults: %+v", cfg)
	}
	c, f := cfg.Ceiling(cfg.Accounts[0])
	if c != 100 || f != 100 {
		t.Fatalf("relay ceilings %v %v", c, f)
	}
	c, f = cfg.Ceiling(cfg.Accounts[1])
	if c != 60 || f != 80 {
		t.Fatalf("my-sub ceilings %v %v", c, f)
	}
}

func TestLoadConfigRejectsBadInput(t *testing.T) {
	for _, body := range []string{
		`{"group_id":12,"accounts":[]}`,
		`{"group_id":12,"mode":"yolo","accounts":[{"id":1,"name":"a","kind":"subscription"}]}`,
		`{"group_id":12,"accounts":[{"id":1,"name":"a","kind":"subscription"},{"id":1,"name":"b","kind":"relay"}]}`,
		`{"group_id":0,"accounts":[{"id":1,"name":"a","kind":"subscription"}]}`,
		`{"group_id":12,"accounts":[{"id":1,"name":"a","kind":"other"}]}`,
	} {
		if _, err := LoadConfig(writeTemp(t, body)); err == nil {
			t.Fatalf("expected error for %s", body)
		}
	}
}

func TestLoadConfigDrainValidation(t *testing.T) {
	cfg, err := LoadConfig(writeTemp(t, `{"group_id":12,"drain_hours":24,"accounts":[{"id":1,"name":"a","kind":"subscription"}]}`))
	if err != nil || cfg.DrainHours != 24 || cfg.DrainModelPattern != "claude-*" {
		t.Fatalf("cfg=%+v err=%v", cfg, err)
	}
	if _, err := LoadConfig(writeTemp(t, `{"group_id":12,"drain_hours":-1,"accounts":[{"id":1,"name":"a","kind":"subscription"}]}`)); err == nil {
		t.Fatal("negative drain_hours must fail")
	}
	if _, err := LoadConfig(writeTemp(t, `{"group_id":12,"drain_hours":24,"drain_model_pattern":"claude-fable-*","accounts":[{"id":1,"name":"a","kind":"subscription"}]}`)); err == nil {
		t.Fatal("drain pattern equal to fable pattern must fail")
	}
}

func TestLoadConfigProbeDefaultsAndValidation(t *testing.T) {
	cfg, err := LoadConfig(writeTemp(t, `{"group_id":12,"accounts":[{"id":1,"name":"a","kind":"subscription","probe_exempt":true},{"id":2,"name":"b","kind":"subscription"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RestartIdleWindows || cfg.ProbeModel != "claude-haiku-4-5-20251001" || cfg.ProbeCooldownHours != 6 {
		t.Fatalf("probe defaults: %+v", cfg)
	}
	if !cfg.Accounts[0].ProbeExempt || cfg.Accounts[1].ProbeExempt {
		t.Fatalf("probe_exempt not honoured: %+v", cfg.Accounts)
	}
	cfg, err = LoadConfig(writeTemp(t, `{"group_id":12,"restart_idle_windows":true,"probe_model":"claude-sonnet-4-5-20250929","probe_cooldown_hours":12,"accounts":[{"id":1,"name":"a","kind":"subscription"}]}`))
	if err != nil || !cfg.RestartIdleWindows || cfg.ProbeModel != "claude-sonnet-4-5-20250929" || cfg.ProbeCooldownHours != 12 {
		t.Fatalf("cfg=%+v err=%v", cfg, err)
	}
	if _, err := LoadConfig(writeTemp(t, `{"group_id":12,"probe_cooldown_hours":-1,"accounts":[{"id":1,"name":"a","kind":"subscription"}]}`)); err == nil {
		t.Fatal("negative probe_cooldown_hours must fail")
	}
}

func TestLoadConfigRefreshKeyEnvValidation(t *testing.T) {
	cfg, err := LoadConfig(writeTemp(t, `{"group_id":12,"accounts":[{"id":1,"name":"a","kind":"subscription","refresh_key_env":"REFRESH_KEY_1"},{"id":2,"name":"b","kind":"subscription","refresh_key_env":"REFRESH_KEY_2"},{"id":3,"name":"c","kind":"subscription"}]}`))
	if err != nil || cfg.Accounts[0].RefreshKeyEnv != "REFRESH_KEY_1" || cfg.Accounts[2].RefreshKeyEnv != "" {
		t.Fatalf("cfg=%+v err=%v", cfg, err)
	}
	for name, body := range map[string]string{
		"relay":     `{"group_id":12,"accounts":[{"id":9,"name":"relay","kind":"relay","refresh_key_env":"REFRESH_KEY_9"}]}`,
		"duplicate": `{"group_id":12,"accounts":[{"id":1,"name":"a","kind":"subscription","refresh_key_env":"REFRESH_KEY"},{"id":2,"name":"b","kind":"subscription","refresh_key_env":"REFRESH_KEY"}]}`,
	} {
		if _, err := LoadConfig(writeTemp(t, body)); err == nil || !strings.Contains(err.Error(), "refresh_key_env") {
			t.Fatalf("%s: expected a refresh_key_env error, got %v", name, err)
		}
	}
}

func TestLoadConfigExportValidation(t *testing.T) {
	cfg, err := LoadConfig(writeTemp(t, `{"group_id":12,"accounts":[{"id":1,"name":"a","kind":"subscription"}],"export":{"path":"usage.json","accounts":[{"id":8,"label":"my-team","provider_instance_id":"claude_xb"},{"id":2,"label":"gpt-2","provider_instance_id":"codex_sub2api"}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Export == nil || cfg.Export.Path != "usage.json" || len(cfg.Export.Accounts) != 2 || cfg.Export.Accounts[0] != (ExportAccount{ID: 8, Label: "my-team", ProviderInstanceID: "claude_xb"}) {
		t.Fatalf("export: %+v", cfg.Export)
	}
	for name, export := range map[string]string{
		"duplicate id": `{"path":"usage.json","accounts":[{"id":8,"label":"a"},{"id":8,"label":"b"}]}`,
		"empty label":  `{"path":"usage.json","accounts":[{"id":8,"label":""}]}`,
		"no accounts":  `{"path":"usage.json","accounts":[]}`,
		"no path":      `{"accounts":[{"id":8,"label":"a"}]}`,
		"bad id":       `{"path":"usage.json","accounts":[{"id":0,"label":"a"}]}`,
	} {
		body := `{"group_id":12,"accounts":[{"id":1,"name":"a","kind":"subscription"}],"export":` + export + `}`
		if _, err := LoadConfig(writeTemp(t, body)); err == nil || !strings.Contains(err.Error(), "export") {
			t.Fatalf("%s: expected an export error, got %v", name, err)
		}
	}
}

// A config without an export block behaves exactly as before 0.5.0.
func TestLoadConfigWithoutExportBlock(t *testing.T) {
	cfg, err := LoadConfig(writeTemp(t, `{"group_id":12,"accounts":[{"id":1,"name":"a","kind":"subscription"}]}`))
	if err != nil || cfg.Export != nil {
		t.Fatalf("cfg.Export=%+v err=%v, want nil", cfg.Export, err)
	}
}
