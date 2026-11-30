package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/515woodpl-dot/pibase/internal/backup"
	"github.com/515woodpl-dot/pibase/internal/control"
)

// A project moved to another server (new master key) keeps working passkeys:
// the stored credential is re-encrypted on import, and the same passkey still
// answers a sign-in check on the new server.
func TestPasskeyFactorSurvivesProjectMove(t *testing.T) {
	e := newAuditEnv(t, nil)
	t.Setenv("PIBASE_WEBAUTHN_ORIGINS", testAppOrigin)
	ctx := context.Background()
	oldRoot := os.Getenv("PIBASE_STORAGE_ROOT")

	e.createUser("passkey-mover@example.test")
	tokens := e.login("passkey-mover@example.test")
	oldServer := &waEnv{t: t, url: e.h.URL, anon: e.p.AnonKey, client: e.h.Client()}
	pk := newSoftPasskey(t, "app.example.test")
	factorID, _ := oldServer.enrol(tokens.Access, "phone", pk)

	exportFile := filepath.Join(t.TempDir(), "move.pibx")
	f, err := os.Create(exportFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := backup.ExportProject(ctx, e.adminURL, e.p.ID, oldRoot, e.master, "correct horse battery", f); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := control.DeleteProject(ctx, e.adminURL, e.p.ID); err != nil {
		t.Fatal(err)
	}
	_ = os.RemoveAll(filepath.Join(oldRoot, e.p.ID))

	newMaster := make([]byte, 32)
	for i := range newMaster {
		newMaster[i] = 77
	}
	newRoot := t.TempDir()
	if _, err := backup.ImportProject(ctx, e.adminURL, newRoot, newMaster, exportFile, "correct horse battery", backup.ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PIBASE_STORAGE_ROOT", newRoot)
	s2, err := New(ctx, databaseURL(t, e.adminURL, "_control", "authenticator", "audit-password"), newMaster, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	h2 := httptest.NewServer(s2.Handler())
	defer h2.Close()
	moved := &waEnv{server: s2, t: t, url: h2.URL, anon: e.p.AnonKey, client: h2.Client()}

	// sign in again on the new server (aal1), then answer with the same passkey
	status, body := moved.call(http.MethodPost, "/auth/v1/token?grant_type=password", "", "", `{"email":"passkey-mover@example.test","password":"audit user password"}`)
	moved.want(200, status, body)
	access := decodeMap(t, body)["access_token"].(string)
	status, body = moved.challenge(access, factorID, testAppOrigin)
	moved.want(200, status, body)
	started := decodeMap(t, body)
	reply := pk.assert(t, nested(started, "webauthn", "credential_request_options"), testAppOrigin, 0x05, 1, nil)
	status, body = moved.call(http.MethodPost, "/auth/v1/factors/"+factorID+"/verify", access, testAppOrigin, `{"challenge_id":"`+started["id"].(string)+`","credential":`+reply+`}`)
	moved.want(200, status, body)
	if decodeMap(t, body)["access_token"] == nil {
		t.Fatalf("no session after the passkey check: %s", body)
	}
}
