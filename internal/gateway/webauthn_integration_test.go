package gateway

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/515woodpl-dot/pibase/internal/control"
	"github.com/515woodpl-dot/pibase/internal/keys"
	"github.com/fxamacker/cbor/v2"
	"github.com/jackc/pgx/v5"
)

const testAppOrigin = "https://app.example.test"

var b64 = base64.RawURLEncoding

// softPasskey is a software stand-in for a phone's passkey: it makes the same
// bytes a real authenticator would, so the server's checks run for real.
type softPasskey struct {
	key       *ecdsa.PrivateKey
	id        []byte
	signCount uint32
	rpID      string
	userID    []byte
}

func newSoftPasskey(t *testing.T, rpID string) *softPasskey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 32)
	if _, err = rand.Read(id); err != nil {
		t.Fatal(err)
	}
	return &softPasskey{key: key, id: id, rpID: rpID}
}

func (k *softPasskey) clientData(t *testing.T, typ, challenge, origin string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"type": typ, "challenge": challenge, "origin": origin, "crossOrigin": false})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (k *softPasskey) rpHash() []byte { h := sha256.Sum256([]byte(k.rpID)); return h[:] }

// register builds the browser's reply to a "create passkey" request.
func (k *softPasskey) register(t *testing.T, options map[string]any, origin string, flags byte) string {
	t.Helper()
	challenge, _ := options["challenge"].(string)
	if user, ok := options["user"].(map[string]any); ok {
		if id, _ := user["id"].(string); id != "" {
			k.userID, _ = b64.DecodeString(id)
		}
	}
	x, y := k.key.PublicKey.X.FillBytes(make([]byte, 32)), k.key.PublicKey.Y.FillBytes(make([]byte, 32))
	cose, err := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: x, -3: y})
	if err != nil {
		t.Fatal(err)
	}
	authData := append([]byte{}, k.rpHash()...)
	authData = append(authData, flags)
	authData = binary.BigEndian.AppendUint32(authData, k.signCount)
	authData = append(authData, make([]byte, 16)...) // AAGUID
	authData = binary.BigEndian.AppendUint16(authData, uint16(len(k.id)))
	authData = append(authData, k.id...)
	authData = append(authData, cose...)
	attestation, err := cbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": authData})
	if err != nil {
		t.Fatal(err)
	}
	reply, _ := json.Marshal(map[string]any{
		"id": b64.EncodeToString(k.id), "rawId": b64.EncodeToString(k.id), "type": "public-key",
		"response": map[string]any{
			"clientDataJSON":    b64.EncodeToString(k.clientData(t, "webauthn.create", challenge, origin)),
			"attestationObject": b64.EncodeToString(attestation),
		},
		"clientExtensionResults": map[string]any{},
	})
	return string(reply)
}

// assert builds the browser's reply to a "use your passkey" request.
func (k *softPasskey) assert(t *testing.T, options map[string]any, origin string, flags byte, counter uint32, key *ecdsa.PrivateKey) string {
	t.Helper()
	challenge, _ := options["challenge"].(string)
	if key == nil {
		key = k.key
	}
	authData := append([]byte{}, k.rpHash()...)
	authData = append(authData, flags)
	authData = binary.BigEndian.AppendUint32(authData, counter)
	clientData := k.clientData(t, "webauthn.get", challenge, origin)
	clientHash := sha256.Sum256(clientData)
	digest := sha256.Sum256(append(append([]byte{}, authData...), clientHash[:]...))
	signature, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	reply, _ := json.Marshal(map[string]any{
		"id": b64.EncodeToString(k.id), "rawId": b64.EncodeToString(k.id), "type": "public-key",
		"response": map[string]any{
			"clientDataJSON":    b64.EncodeToString(clientData),
			"authenticatorData": b64.EncodeToString(authData),
			"signature":         b64.EncodeToString(signature),
			"userHandle":        b64.EncodeToString(k.userID),
		},
		"clientExtensionResults": map[string]any{},
	})
	return string(reply)
}

type waEnv struct {
	projectURL string
	server     *Server
	t          *testing.T
	url        string
	anon       string
	jwtSecret  []byte
	client     *http.Client
}

// resetRates clears the per-minute sign-in counters so one test can make more
// passkey attempts than a real user would in a minute. The limit itself is
// covered by its own tests.
func (e *waEnv) resetRates() {
	e.server.rateMu.Lock()
	defer e.server.rateMu.Unlock()
	e.server.authRates = map[string]rateWindow{}
}

func (e *waEnv) call(method, path, bearer, origin, body string) (int, []byte) {
	e.t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, e.url+path, reader)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("apikey", e.anon)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func (e *waEnv) want(status int, got int, body []byte) []byte {
	e.t.Helper()
	if got != status {
		e.t.Fatalf("status = %d, want %d: %s", got, status, body)
	}
	return body
}

// signIn creates a confirmed user and returns an aal1 access token.
func (e *waEnv) signIn(email string) string {
	e.t.Helper()
	const pw = "correct horse battery staple"
	status, body := e.call(http.MethodPost, "/auth/v1/signup", "", "", `{"email":"`+email+`","password":"`+pw+`"}`)
	e.want(200, status, body)
	var created struct {
		Confirmation string `json:"confirmation_token"`
	}
	if err := json.Unmarshal(body, &created); err != nil || created.Confirmation == "" {
		e.t.Fatalf("signup response: %s", body)
	}
	status, body = e.call(http.MethodGet, "/auth/v1/verify?token="+url.QueryEscape(created.Confirmation)+"&type=signup", "", "", "")
	if status >= 400 {
		e.t.Fatalf("confirm: %d %s", status, body)
	}
	return e.login(email, pw)
}

func (e *waEnv) login(email, pw string) string {
	e.t.Helper()
	status, body := e.call(http.MethodPost, "/auth/v1/token?grant_type=password", "", "", `{"email":"`+email+`","password":"`+pw+`"}`)
	e.want(200, status, body)
	var s struct {
		Access string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &s); err != nil || s.Access == "" {
		e.t.Fatalf("login response: %s", body)
	}
	return s.Access
}

func (e *waEnv) claims(access string) keys.Claims {
	e.t.Helper()
	c, err := keys.VerifyJWT(access, e.jwtSecret, time.Now())
	if err != nil {
		e.t.Fatalf("JWT: %v", err)
	}
	return c
}

func decodeMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("not JSON: %s", raw)
	}
	return out
}

func nested(m map[string]any, path ...string) map[string]any {
	for _, key := range path {
		next, _ := m[key].(map[string]any)
		m = next
	}
	return m
}

func newWebAuthnEnv(t *testing.T) (*waEnv, func()) {
	t.Helper()
	adminURL := os.Getenv("PIBASE_TEST_ADMIN_DATABASE_URL")
	if adminURL == "" {
		t.Skip("PIBASE_TEST_ADMIN_DATABASE_URL is not set")
	}
	ctx := context.Background()
	const password = "integration-auth-password"
	masterKey := bytes.Repeat([]byte{7}, 32)
	if err := control.Bootstrap(ctx, adminURL, password); err != nil {
		t.Fatal(err)
	}
	p, err := control.CreateProject(ctx, adminURL, "gateway-webauthn", masterKey)
	if err != nil {
		t.Fatal(err)
	}
	exerciseM6cUpgrade(t, adminURL, p)
	t.Setenv("PIBASE_AUTH_EXPOSE_TOKENS", "true")
	t.Setenv("PIBASE_ENV", "test")
	t.Setenv("PIBASE_WEBAUTHN_ORIGINS", testAppOrigin)
	server, err := New(ctx, databaseURL(t, adminURL, "_control", "authenticator", password), masterKey, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server.Handler())
	env := &waEnv{projectURL: databaseURL(t, adminURL, p.Database, parsedUsername(t, adminURL), urlPassword(t, adminURL)), server: server, t: t, url: httpServer.URL, anon: p.AnonKey, jwtSecret: gatewayJWTSecret(t, adminURL, p.ID, masterKey), client: httpServer.Client()}
	return env, func() { httpServer.Close(); server.Close(); cleanupGatewayProject(t, adminURL, p) }
}

// enrol registers a passkey for the user and returns it with the aal2 token.
func (e *waEnv) enrol(access, name string, pk *softPasskey) (factorID, aal2 string) {
	e.t.Helper()
	status, body := e.call(http.MethodPost, "/auth/v1/factors", access, testAppOrigin, `{"factor_type":"webauthn","friendly_name":"`+name+`"}`)
	e.want(200, status, body)
	started := decodeMap(e.t, body)
	options := nested(started, "webauthn", "credential_creation_options")
	if options == nil || started["challenge_id"] == nil {
		e.t.Fatalf("enrol response: %s", body)
	}
	if nested(options, "authenticatorSelection")["userVerification"] != "required" {
		e.t.Fatalf("registration must require user verification: %s", body)
	}
	factorID, _ = started["id"].(string)
	reply := pk.register(e.t, options, testAppOrigin, 0x45)
	status, body = e.call(http.MethodPost, "/auth/v1/factors/"+factorID+"/verify", access, testAppOrigin, `{"challenge_id":"`+started["challenge_id"].(string)+`","credential":`+reply+`}`)
	e.want(200, status, body)
	return factorID, decodeMap(e.t, body)["access_token"].(string)
}

func (e *waEnv) challenge(access, factorID, origin string) (int, []byte) {
	return e.call(http.MethodPost, "/auth/v1/factors/"+factorID+"/challenge", access, origin, `{}`)
}

func TestWebAuthnPasskeyFactor(t *testing.T) {
	e, done := newWebAuthnEnv(t)
	defer done()
	email := "webauthn-" + time.Now().Format("150405.000") + "@example.test"
	access := e.signIn(email)
	if c := e.claims(access); c.AAL != "aal1" {
		t.Fatalf("starts at %s", c.AAL)
	}
	pk := newSoftPasskey(t, "app.example.test")
	// Registering a passkey upgrades (and so ends) the aal1 session, so later steps sign in again.
	fresh1 := func() string { e.resetRates(); return e.login(email, "correct horse battery staple") }
	var factorID string
	counter := uint32(100) // the stored signature counter only moves forward
	// aal2 signs in and answers with the registered passkey: the session that may add factors.
	aal2 := func() string {
		access := fresh1()
		status, body := e.challenge(access, factorID, testAppOrigin)
		e.want(200, status, body)
		started := decodeMap(t, body)
		counter++
		reply := pk.assert(t, nested(started, "webauthn", "credential_request_options"), testAppOrigin, 0x05, counter, nil)
		status, body = e.call(http.MethodPost, "/auth/v1/factors/"+factorID+"/verify", access, testAppOrigin, `{"challenge_id":"`+started["id"].(string)+`","credential":`+reply+`}`)
		e.want(200, status, body)
		return decodeMap(t, body)["access_token"].(string)
	}

	t.Run("registration upgrades the session to aal2 with the webauthn method", func(t *testing.T) {
		var upgraded string
		factorID, upgraded = e.enrol(access, "my phone", pk)
		c := e.claims(upgraded)
		if c.AAL != "aal2" || !bytes.Contains(c.JSON, []byte(`"method":"webauthn"`)) {
			t.Fatalf("claims after registration: %s", c.JSON)
		}
		status, body := e.call(http.MethodGet, "/auth/v1/user", upgraded, "", "")
		e.want(200, status, body)
		if !bytes.Contains(body, []byte(`"factor_type":"webauthn"`)) || !bytes.Contains(body, []byte(`"status":"verified"`)) {
			t.Fatalf("user factors: %s", body)
		}
		// the stored credential is encrypted, never plain
		if bytes.Contains(body, []byte(b64.EncodeToString(pk.id))) {
			t.Fatal("credential id leaked in the user response")
		}

		t.Run("sign-in check with the passkey gives aal2", func(t *testing.T) {
			e.resetRates()
			fresh := e.login(email, "correct horse battery staple") // aal1 again
			if c := e.claims(fresh); c.AAL != "aal1" {
				t.Fatalf("new login is %s", c.AAL)
			}
			status, body := e.challenge(fresh, factorID, testAppOrigin)
			e.want(200, status, body)
			started := decodeMap(t, body)
			options := nested(started, "webauthn", "credential_request_options")
			if options == nil || nested(started, "webauthn")["credential_request_options"] == nil {
				t.Fatalf("challenge response: %s", body)
			}
			if options["userVerification"] != "required" {
				t.Fatalf("assertion must require user verification: %s", body)
			}
			id := started["id"].(string)
			good := pk.assert(t, options, testAppOrigin, 0x05, 1, nil)
			status, body = e.call(http.MethodPost, "/auth/v1/factors/"+factorID+"/verify", fresh, testAppOrigin, `{"challenge_id":"`+id+`","credential":`+good+`}`)
			e.want(200, status, body)
			if c := e.claims(decodeMap(t, body)["access_token"].(string)); c.AAL != "aal2" || !bytes.Contains(c.JSON, []byte(`"method":"webauthn"`)) {
				t.Fatalf("claims after sign-in: %s", c.JSON)
			}
			// the aal1 session that was upgraded has ended
			status, body = e.call(http.MethodPost, "/auth/v1/factors/"+factorID+"/verify", fresh, testAppOrigin, `{"challenge_id":"`+id+`","credential":`+good+`}`)
			e.want(401, status, body)
			// an attacker replaying the same answer from another session is refused too
			again := e.login(email, "correct horse battery staple")
			status, body = e.call(http.MethodPost, "/auth/v1/factors/"+factorID+"/verify", again, testAppOrigin, `{"challenge_id":"`+id+`","credential":`+good+`}`)
			e.want(400, status, body)
		})

		attempt := func(name string, mutate func(options map[string]any) (string, string), want int) {
			t.Run(name, func(t *testing.T) {
				e.resetRates()
				fresh := e.login(email, "correct horse battery staple")
				status, body := e.challenge(fresh, factorID, testAppOrigin)
				e.want(200, status, body)
				started := decodeMap(t, body)
				reply, origin := mutate(nested(started, "webauthn", "credential_request_options"))
				status, body = e.call(http.MethodPost, "/auth/v1/factors/"+factorID+"/verify", fresh, origin, `{"challenge_id":"`+started["id"].(string)+`","credential":`+reply+`}`)
				e.want(want, status, body)
			})
		}
		other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		attempt("a signature from a different key is refused", func(o map[string]any) (string, string) {
			return pk.assert(t, o, testAppOrigin, 0x05, 5, other), testAppOrigin
		}, 400)
		attempt("an answer without user verification (no fingerprint) is refused", func(o map[string]any) (string, string) {
			return pk.assert(t, o, testAppOrigin, 0x01, 6, nil), testAppOrigin
		}, 400)
		attempt("an answer made for another website origin is refused", func(o map[string]any) (string, string) {
			return pk.assert(t, o, "https://evil.example.test", 0x05, 7, nil), testAppOrigin
		}, 400)
		attempt("a counter that goes backwards (cloned authenticator) is refused", func(o map[string]any) (string, string) {
			return pk.assert(t, o, testAppOrigin, 0x05, 0, nil), testAppOrigin
		}, 400)
		attempt("a wrong challenge is refused", func(o map[string]any) (string, string) {
			o["challenge"] = b64.EncodeToString([]byte("not-the-server-challenge-123456"))
			return pk.assert(t, o, testAppOrigin, 0x05, 8, nil), testAppOrigin
		}, 400)
		attempt("the correct answer still works after those failures", func(o map[string]any) (string, string) {
			return pk.assert(t, o, testAppOrigin, 0x05, 9, nil), testAppOrigin
		}, 200)

		t.Run("removing a verified passkey needs an aal2 session", func(t *testing.T) {
			e.resetRates()
			fresh := e.login(email, "correct horse battery staple")
			status, body := e.call(http.MethodDelete, "/auth/v1/factors/"+factorID, fresh, "", "")
			e.want(422, status, body)
		})
	})

	t.Run("with a verified passkey, a password-only session cannot add another factor", func(t *testing.T) {
		access := fresh1()
		status, body := e.call(http.MethodPost, "/auth/v1/factors", access, testAppOrigin, `{"factor_type":"webauthn","friendly_name":"attacker key"}`)
		e.want(422, status, body)
		status, body = e.call(http.MethodPost, "/auth/v1/factors", access, "", `{"factor_type":"totp","friendly_name":"attacker app"}`)
		e.want(422, status, body)
	})

	t.Run("an aal2 session can add another factor", func(t *testing.T) {
		status, body := e.call(http.MethodPost, "/auth/v1/factors", aal2(), "", `{"factor_type":"totp","friendly_name":"backup app"}`)
		e.want(200, status, body)
	})

	t.Run("an enrolment started earlier cannot be finished with a password-only session", func(t *testing.T) {
		status, body := e.call(http.MethodPost, "/auth/v1/factors", aal2(), testAppOrigin, `{"factor_type":"webauthn","friendly_name":"half done"}`)
		e.want(200, status, body)
		started := decodeMap(t, body)
		stranger := newSoftPasskey(t, "app.example.test")
		reply := stranger.register(t, nested(started, "webauthn", "credential_creation_options"), testAppOrigin, 0x45)
		status, body = e.call(http.MethodPost, "/auth/v1/factors/"+started["id"].(string)+"/verify", fresh1(), testAppOrigin, `{"challenge_id":"`+started["challenge_id"].(string)+`","credential":`+reply+`}`)
		e.want(422, status, body)
	})

	t.Run("a TOTP enrolment started earlier cannot be finished with a password-only session", func(t *testing.T) {
		status, body := e.call(http.MethodPost, "/auth/v1/factors", aal2(), "", `{"factor_type":"totp","friendly_name":"half done app"}`)
		e.want(200, status, body)
		started := decodeMap(t, body)
		secret, _ := nested(started, "totp")["secret"].(string)
		password := fresh1()
		status, body = e.challenge(password, started["id"].(string), "")
		e.want(200, status, body)
		code, err := totpCode(secret, time.Now().Unix()/30)
		if err != nil {
			t.Fatal(err)
		}
		status, body = e.call(http.MethodPost, "/auth/v1/factors/"+started["id"].(string)+"/verify", password, "", `{"challenge_id":"`+decodeMap(t, body)["id"].(string)+`","code":"`+code+`"}`)
		e.want(422, status, body)
	})

	t.Run("enrolments abandoned for more than a day are cleaned up", func(t *testing.T) {
		conn, err := pgx.Connect(context.Background(), e.projectURL)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(context.Background())
		var stale string
		if err := conn.QueryRow(context.Background(), `INSERT INTO auth.mfa_factors(id,user_id,factor_type,status,friendly_name,secret_encrypted,created_at)
SELECT gen_random_uuid(), user_id, 'totp', 'unverified', 'stale', '\x00', now() - interval '2 days' FROM auth.mfa_factors WHERE id=$1 RETURNING id::text`, factorID).Scan(&stale); err != nil {
			t.Fatal(err)
		}
		status, body := e.call(http.MethodPost, "/auth/v1/factors", aal2(), "", `{"factor_type":"totp","friendly_name":"fresh"}`)
		e.want(200, status, body)
		var left int
		if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM auth.mfa_factors WHERE id=$1`, stale).Scan(&left); err != nil || left != 0 {
			t.Fatalf("stale enrolment still there (%d, %v)", left, err)
		}
	})

	t.Run("origins that are not allowed cannot use passkeys", func(t *testing.T) {
		access := aal2()
		status, body := e.call(http.MethodPost, "/auth/v1/factors", access, "https://evil.example.test", `{"factor_type":"webauthn","friendly_name":"x"}`)
		e.want(403, status, body)
		status, body = e.call(http.MethodPost, "/auth/v1/factors", access, "", `{"factor_type":"webauthn","friendly_name":"x"}`)
		e.want(400, status, body)
		status, body = e.call(http.MethodPost, "/auth/v1/factors", access, "http://app.example.test", `{"factor_type":"webauthn","friendly_name":"x"}`)
		if status != 403 && status != 200 { // plain http is only refused in production mode
			t.Fatalf("plain http origin: %d %s", status, body)
		}
	})

	t.Run("a passkey that skips the fingerprint check cannot be registered", func(t *testing.T) {
		access := aal2()
		weak := newSoftPasskey(t, "app.example.test")
		status, body := e.call(http.MethodPost, "/auth/v1/factors", access, testAppOrigin, `{"factor_type":"webauthn","friendly_name":"no-uv"}`)
		e.want(200, status, body)
		started := decodeMap(t, body)
		reply := weak.register(t, nested(started, "webauthn", "credential_creation_options"), testAppOrigin, 0x41) // no UV flag
		status, body = e.call(http.MethodPost, "/auth/v1/factors/"+started["id"].(string)+"/verify", access, testAppOrigin, `{"challenge_id":"`+started["challenge_id"].(string)+`","credential":`+reply+`}`)
		e.want(400, status, body)
	})

	t.Run("the same authenticator cannot be registered twice", func(t *testing.T) {
		access := aal2()
		status, body := e.call(http.MethodPost, "/auth/v1/factors", access, testAppOrigin, `{"factor_type":"webauthn","friendly_name":"again"}`)
		e.want(200, status, body)
		started := decodeMap(t, body)
		options := nested(started, "webauthn", "credential_creation_options")
		if ex, _ := options["excludeCredentials"].([]any); len(ex) == 0 {
			t.Fatalf("the registered passkey should be excluded: %s", body)
		}
		reply := pk.register(t, options, testAppOrigin, 0x45)
		status, body = e.call(http.MethodPost, "/auth/v1/factors/"+started["id"].(string)+"/verify", access, testAppOrigin, `{"challenge_id":"`+started["challenge_id"].(string)+`","credential":`+reply+`}`)
		e.want(422, status, body)
	})

	t.Run("a passkey cannot be answered with a TOTP code and vice versa", func(t *testing.T) {
		access := aal2()
		status, body := e.call(http.MethodPost, "/auth/v1/factors", access, testAppOrigin, `{"factor_type":"webauthn","friendly_name":"pending"}`)
		e.want(200, status, body)
		started := decodeMap(t, body)
		status, body = e.call(http.MethodPost, "/auth/v1/factors/"+started["id"].(string)+"/verify", access, testAppOrigin, `{"challenge_id":"`+started["challenge_id"].(string)+`","code":"123456"}`)
		e.want(400, status, body)
		// an unfinished passkey cannot be challenged for sign-in
		status, body = e.challenge(access, started["id"].(string), testAppOrigin)
		e.want(422, status, body)
	})

	t.Run("unknown factor types are still rejected", func(t *testing.T) {
		access := fresh1()
		status, body := e.call(http.MethodPost, "/auth/v1/factors", access, "", `{"factor_type":"sms"}`)
		e.want(400, status, body)
	})
}
