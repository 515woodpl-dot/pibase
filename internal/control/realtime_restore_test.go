package control

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRealtimeTriggerTable(t *testing.T) {
	for _, test := range []struct {
		line  string
		table string
		ok    bool
	}{
		{"4012; 2620 38701 TRIGGER public jobs pibase_realtime_change p_a21068a7_admin", "jobs", true},
		{"4013; 2620 38702 TRIGGER public job_checklist pibase_realtime_change p_a21068a7_admin", "job_checklist", true},
		{"4014; 2620 38703 TRIGGER public _Odd_1 pibase_realtime_change p_a21068a7_admin", "_Odd_1", true},
		// Other triggers stay in the restore: only PIBASE's realtime trigger needs the helper.
		{"3916; 2620 38377 TRIGGER public jobs google_job_sync p_a21068a7_admin", "", false},
		{"3917; 2620 38630 TRIGGER public jobs jobs_done_at p_a21068a7_admin", "", false},
		// Managed schemas are not restored from the public dump.
		{"3910; 2620 37758 TRIGGER auth refresh_tokens pibase_session_revocation postgres", "", false},
		{"4020; 2620 1 TRIGGER realtime jobs pibase_realtime_change postgres", "", false},
		// Anything not read with certainty is left alone so the restore fails loudly.
		{"4015; 2620 38704 TRIGGER public my table pibase_realtime_change p_x_admin", "", false},
		{"4016; 2620 38705 TRIGGER public ta;ble pibase_realtime_change p_x_admin", "", false},
		{"4017; 2620 38706 TRIGGER public jobs pibase_realtime_change", "", false},
		{"; 2620 38707 TRIGGER public jobs pibase_realtime_change p_x_admin", "", false},
		{"4018; 2620 38708 TABLE public jobs p_x_admin", "", false},
		{";4019; 2620 TRIGGER public jobs pibase_realtime_change p_x_admin extra", "", false},
		// A commented-out entry was deliberately excluded and must not be re-enabled.
		{";4012; 2620 38701 TRIGGER public jobs pibase_realtime_change p_a21068a7_admin", "", false},
		{"; 4012; 2620 38701 TRIGGER public jobs pibase_realtime_change p_a21068a7_admin", "", false},
		{"", "", false},
	} {
		table, ok := RealtimeTriggerTable(test.line)
		if table != test.table || ok != test.ok {
			t.Errorf("%q: got (%q, %v), want (%q, %v)", test.line, table, ok, test.table, test.ok)
		}
	}
}

func TestStripRealtimeTriggersLeavesEverythingElse(t *testing.T) {
	list := strings.Join([]string{
		";", "; Archive created at 2026-12-04", "3000; 1259 100 TABLE public jobs p_x_admin",
		"3001; 1259 101 TABLE public stock p_x_admin",
		"4012; 2620 38701 TRIGGER public jobs pibase_realtime_change p_x_admin",
		"4013; 2620 38702 TRIGGER public jobs google_job_sync p_x_admin",
		"4014; 2620 38703 TRIGGER public stock pibase_realtime_change p_x_admin",
		"4015; 2620 38704 TRIGGER public jobs pibase_realtime_change p_x_admin",
		"4016; 2620 38705 TRIGGER public my table pibase_realtime_change p_x_admin",
		"",
	}, "\n")
	path := filepath.Join(t.TempDir(), "restore.list")
	if err := os.WriteFile(path, []byte(list), 0o600); err != nil {
		t.Fatal(err)
	}
	tables, err := StripRealtimeTriggers(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"jobs", "stock"}; !reflect.DeepEqual(tables, want) {
		t.Fatalf("tables %v, want %v (in archive order, each once)", tables, want)
	}
	got, _ := os.ReadFile(path)
	for _, kept := range []string{"TABLE public jobs", "TABLE public stock", "google_job_sync", "my table pibase_realtime_change", "Archive created"} {
		if !strings.Contains(string(got), kept) {
			t.Errorf("%q must stay in the list:\n%s", kept, got)
		}
	}
	if strings.Contains(string(got), "38701") || strings.Contains(string(got), "38703") || strings.Contains(string(got), "38704") {
		t.Errorf("realtime trigger entries must be removed:\n%s", got)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("list file mode %v, want 0600", info.Mode().Perm())
	}
	if _, err := StripRealtimeTriggers(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("a missing list file must be an error")
	}
}
