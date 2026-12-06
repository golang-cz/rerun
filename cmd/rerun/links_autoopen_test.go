package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A top-level link takes url:, autoopen:, and desc:, and the short form keeps autoopen off.
func TestParseLinkLongFormAutoOpen(t *testing.T) {
	cfg, err := writeOpenConfig(t, "links:\n  Docs: https://example.com/docs\n  Logs:\n    url: http://localhost:9428\n    autoopen: true\n    desc: VictoriaLogs UI\n  Plain:\n    url: ./plain.sh\n    autoopen: false\ntargets:\n  web:\n    run: x\n")
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	dir := filepath.Dir(cfg.Path)
	want := []Link{
		{Name: "Docs", Value: "https://example.com/docs", Dir: dir},
		{Name: "Logs", Value: "http://localhost:9428", Desc: "VictoriaLogs UI", Dir: dir, AutoOpen: true},
		{Name: "Plain", Value: "./plain.sh", Dir: dir},
	}
	if !slices.Equal(cfg.Links, want) {
		t.Fatalf("links = %+v, want %+v", cfg.Links, want)
	}
}

// The old link: key inside a links: entry is an error that names rerun -migrate.
func TestParseLinkOldLinkKeyPointsAtMigrate(t *testing.T) {
	_, err := writeOpenConfig(t, "links:\n  Logs:\n    link: http://localhost:9428\ntargets:\n  web:\n    run: x\n")
	if err == nil || !strings.Contains(err.Error(), `links: link "Logs": link: was renamed to url: (run rerun -migrate)`) {
		t.Fatalf("err = %v, want the rename error pointing at rerun -migrate", err)
	}
}

func TestParseLinkAutoOpenMustBeBool(t *testing.T) {
	_, err := writeOpenConfig(t, "links:\n  Logs:\n    url: http://localhost:9428\n    autoopen: maybe\ntargets:\n  web:\n    run: x\n")
	if err == nil || !strings.Contains(err.Error(), `links: link "Logs": autoopen: expected true or false`) {
		t.Fatalf("err = %v, want a bool error on autoopen:", err)
	}
}

func TestParseLinkUnknownKeyNamesTheNewKeys(t *testing.T) {
	_, err := writeOpenConfig(t, "links:\n  Logs:\n    url: http://localhost:9428\n    open: true\ntargets:\n  web:\n    run: x\n")
	if err == nil || !strings.Contains(err.Error(), `links: link "Logs": unknown key "open", expected url:, autoopen: or desc:`) {
		t.Fatalf("err = %v, want an unknown-key error naming url:, autoopen:, desc:", err)
	}
}

// A target's link: takes the same mapping as a top-level link, and the string form still works.
func TestParseTargetLinkLongForm(t *testing.T) {
	cfg, err := writeOpenConfig(t, "targets:\n  api:\n    run: x\n    link: http://localhost:8080\n  web:\n    run: y\n    link:\n      url: http://localhost:3000\n      autoopen: true\n      desc: Admin UI\n")
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	api, web := cfg.Targets[0], cfg.Targets[1]
	if api.Link != "http://localhost:8080" || api.LinkAutoOpen || api.LinkDesc != "" {
		t.Errorf("api link = %q auto %v desc %q, want the short form only", api.Link, api.LinkAutoOpen, api.LinkDesc)
	}
	if web.Link != "http://localhost:3000" || !web.LinkAutoOpen || web.LinkDesc != "Admin UI" {
		t.Errorf("web link = %q auto %v desc %q, want the long form", web.Link, web.LinkAutoOpen, web.LinkDesc)
	}
}

func TestParseTargetLinkErrors(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantSub string
	}{
		{"old link key", "    link:\n      link: http://a.test\n", `target "web": link: link: was renamed to url:`},
		{"unknown key", "    link:\n      url: http://a.test\n      open: true\n", `target "web": link: unknown key "open"`},
		{"missing url", "    link:\n      desc: only a desc\n", `target "web": link: missing url:`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := writeOpenConfig(t, "targets:\n  web:\n    run: x\n"+tt.body)
			if err == nil || !strings.Contains(err.Error(), tt.wantSub) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantSub)
			}
		})
	}
}

// A target's old link: key gets no migrate hint, since migrate only walks top-level links:.
func TestParseTargetOldLinkKeyHasNoMigrateHint(t *testing.T) {
	_, err := writeOpenConfig(t, "targets:\n  web:\n    run: x\n    link:\n      link: http://a.test\n")
	if err == nil || !strings.Contains(err.Error(), `target "web": link: link: was renamed to url:`) || strings.Contains(err.Error(), "migrate") {
		t.Fatalf("err = %v, want the target rename error with no rerun -migrate hint", err)
	}
}

// A target with no health: opens its autoopen link on its first start only, never on a restart.
func TestAutoOpenTargetOnceWithoutHealth(t *testing.T) {
	opened := stubOpen(t)
	web := target("web")
	web.Link, web.LinkAutoOpen = "http://localhost:3000", true
	m := newTestModel(t, web)

	m.applyEvent(event{kind: evStarted, target: "web"})
	m.applyEvent(event{kind: evExited, target: "web", code: 1})
	m.applyEvent(event{kind: evStarted, target: "web", restart: true})
	if len(*opened) != 1 || (*opened)[0] != "http://localhost:3000" {
		t.Fatalf("opened = %q, want the link once on the first start", *opened)
	}
}

// A target with health: opens on its first passing probe, not on its start.
func TestAutoOpenTargetWaitsForHealthyProbe(t *testing.T) {
	opened := stubOpen(t)
	web := target("web")
	web.Health = "http://localhost:3000/healthz"
	web.Link, web.LinkAutoOpen = "http://localhost:3000", true
	m := newTestModel(t, web)

	m.applyEvent(event{kind: evStarted, target: "web"})
	m.applyEvent(event{kind: evHealth, target: "web", health: healthUnhealthy})
	if len(*opened) != 0 {
		t.Fatalf("opened = %q before a passing probe, want none", *opened)
	}
	m.applyEvent(event{kind: evHealth, target: "web", health: healthHealthy})
	m.applyEvent(event{kind: evHealth, target: "web", health: healthHealthy})
	m.applyEvent(event{kind: evExited, target: "web", code: 1})
	m.applyEvent(event{kind: evStarted, target: "web", restart: true})
	m.applyEvent(event{kind: evHealth, target: "web", health: healthHealthy})
	if len(*opened) != 1 {
		t.Fatalf("opened = %q, want the link once across probes, a crash and a restart", *opened)
	}
}

// A healthy probe from before the target's start is not its run, so it leaves the open for the real one.
func TestAutoOpenIgnoresProbeBeforeStart(t *testing.T) {
	opened := stubOpen(t)
	web := target("web")
	web.Health = "http://localhost:3000/healthz"
	web.Link, web.LinkAutoOpen = "http://localhost:3000", true
	m := newTestModel(t, web)

	m.applyEvent(event{kind: evHealth, target: "web", health: healthHealthy, runAt: m.now})
	if len(*opened) != 0 {
		t.Fatalf("opened = %q from a probe before the start, want none", *opened)
	}
	start := m.now.Add(time.Second)
	m.applyEvent(event{kind: evStarted, target: "web", at: start})
	m.applyEvent(event{kind: evHealth, target: "web", health: healthHealthy, runAt: start})
	if len(*opened) != 1 {
		t.Fatalf("opened = %q after the start and a healthy probe, want the link once", *opened)
	}
}

// A top-level link with autoopen: opens as rerun starts, and a plain one stays shut.
func TestAutoOpenTopLevelLinksOnInit(t *testing.T) {
	opened := stubOpen(t)
	m := newTestModel(t)
	m.links = []Link{
		{Name: "Logs", Value: "http://localhost:9428", AutoOpen: true},
		{Name: "Docs", Value: "https://example.com/docs"},
	}
	m.Init()
	if len(*opened) != 1 || (*opened)[0] != "http://localhost:9428" {
		t.Fatalf("opened = %q, want only the autoopen link", *opened)
	}
}

// Two long-form links on one flow line both migrate, so each rename must leave the next key's column right.
func TestMigrateRenamesTwoLinksOnOneLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), ConfigFileName)
	writeFile(t, path, "links: {A: {link: http://a.test}, B: {link: http://b.test}}\n")

	plans, err := migrateInPlace(path)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if len(plans) != 1 || !slices.Equal(plans[0].links, []string{"A", "B"}) {
		t.Fatalf("plans = %+v, want one file with links A and B", plans)
	}
	got, _ := os.ReadFile(path)
	want := "links: {A: {url: http://a.test}, B: {url: http://b.test}}\n"
	if string(got) != want {
		t.Fatalf("migrated file = %q, want %q", got, want)
	}
}

// Migrate turns a long-form links: entry's link: into url:, and keeps comments and other keys.
func TestMigrateRenamesLinkKeyToURL(t *testing.T) {
	path := filepath.Join(t.TempDir(), ConfigFileName)
	writeFile(t, path, "links:\n  Logs:   # the UI\n    link: http://localhost:9428\n    desc: VictoriaLogs\n  Docs: https://example.com/docs\n")

	plans, err := migrateInPlace(path)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if len(plans) != 1 || !slices.Equal(plans[0].links, []string{"Logs"}) || len(plans[0].targets) != 0 {
		t.Fatalf("plans = %+v, want one file with the Logs link", plans)
	}
	got, _ := os.ReadFile(path)
	want := "links:\n  Logs:   # the UI\n    url: http://localhost:9428\n    desc: VictoriaLogs\n  Docs: https://example.com/docs\n"
	if string(got) != want {
		t.Fatalf("migrated file:\n%s\nwant:\n%s", got, want)
	}
}

func TestMigrateRejectsLinkAndURLTogether(t *testing.T) {
	path := filepath.Join(t.TempDir(), ConfigFileName)
	writeFile(t, path, "links:\n  Logs:\n    link: http://a.test\n    url: http://b.test\n")

	if _, err := planMigration(path); err == nil || !strings.Contains(err.Error(), `link "Logs" has both link: and url:`) {
		t.Fatalf("err = %v, want a refusal to migrate a link with both keys", err)
	}
}
