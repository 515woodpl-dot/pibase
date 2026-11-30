package gateway

// Passkeys (WebAuthn) as a second factor. They sit next to TOTP in the same
// MFA endpoints and the same aal1 -> aal2 session upgrade:
//
//	POST   /auth/v1/factors                  {"factor_type":"webauthn"}      starts a registration
//	POST   /auth/v1/factors/{id}/verify      {"challenge_id","credential"}   finishes it (aal2 session)
//	POST   /auth/v1/factors/{id}/challenge                                    starts a sign-in check
//	POST   /auth/v1/factors/{id}/verify      {"challenge_id","credential"}   finishes it (aal2 session)
//
// The browser talks to the web app, not to this gateway, so the relying party
// is the web app's origin (the request's Origin header). That origin must be
// this gateway's own origin or be listed in PIBASE_WEBAUTHN_ORIGINS
// (comma-separated, https only in production); anything else is refused.
// User verification (fingerprint, face or device PIN) is always required.
//
// A credential is stored encrypted with the project master key, like TOTP
// secrets, so a project moved to another server re-encrypts it the same way.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/515woodpl-dot/pibase/internal/auth"
	"github.com/515woodpl-dot/pibase/internal/keys"
	"github.com/515woodpl-dot/pibase/internal/secretbox"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/jackc/pgx/v5"
)

const (
	factorTypeWebAuthn   = "webauthn"
	webauthnChallengeTTL = 5 * time.Minute
	maxWebAuthnBodyField = 16 << 10
)

// waUser adapts a signed-in auth.users row to the library.
type waUser struct {
	id    []byte
	name  string
	creds []webauthn.Credential
}

func (u waUser) WebAuthnID() []byte                         { return u.id }
func (u waUser) WebAuthnName() string                       { return u.name }
func (u waUser) WebAuthnDisplayName() string                { return u.name }
func (u waUser) WebAuthnCredentials() []webauthn.Credential { return u.creds }

func newWAUser(userID, email string, creds ...webauthn.Credential) waUser {
	id, err := hex.DecodeString(strings.ReplaceAll(userID, "-", ""))
	if err != nil || len(id) == 0 {
		id = []byte(userID)
	}
	if email == "" {
		email = userID
	}
	return waUser{id: id, name: email, creds: creds}
}

// webauthnOriginAllowed decides which web app origins may use passkeys.
func webauthnOriginAllowed(r *http.Request, origin string) bool {
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" || parsed.Path != "" || parsed.RawQuery != "" || parsed.User != nil {
		return false
	}
	if parsed.Scheme != "https" && parsed.Scheme != "http" {
		return false
	}
	if os.Getenv("PIBASE_ENV") == "production" && parsed.Scheme != "https" {
		return false
	}
	if origin == requestOrigin(r) {
		return true
	}
	for _, candidate := range strings.Split(os.Getenv("PIBASE_WEBAUTHN_ORIGINS"), ",") {
		if strings.TrimSpace(candidate) == origin {
			return true
		}
	}
	return false
}

func webauthnFor(r *http.Request) (*webauthn.WebAuthn, error) {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return nil, httpError(http.StatusBadRequest, "passkeys need an Origin header")
	}
	if !webauthnOriginAllowed(r, origin) {
		return nil, httpError(http.StatusForbidden, "this origin is not allowed for passkeys (see PIBASE_WEBAUTHN_ORIGINS)")
	}
	parsed, _ := url.Parse(origin)
	return webauthn.New(&webauthn.Config{
		RPDisplayName: "pibase",
		RPID:          parsed.Hostname(),
		RPOrigins:     []string{origin},
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey:      protocol.ResidentKeyRequirementPreferred,
			UserVerification: protocol.VerificationRequired,
		},
		AttestationPreference: protocol.PreferNoAttestation,
		Timeouts: webauthn.TimeoutsConfig{
			Login:        webauthn.TimeoutConfig{Enforce: true, Timeout: webauthnChallengeTTL, TimeoutUVD: webauthnChallengeTTL},
			Registration: webauthn.TimeoutConfig{Enforce: true, Timeout: webauthnChallengeTTL, TimeoutUVD: webauthnChallengeTTL},
		},
	})
}

func (s *Server) sealCredential(c webauthn.Credential) ([]byte, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	return secretbox.Encrypt(s.masterKey, raw)
}

// openCredential returns the stored credential; a factor that has not finished
// registering holds an empty placeholder.
func (s *Server) openCredential(encrypted []byte) (webauthn.Credential, bool, error) {
	var c webauthn.Credential
	raw, err := secretbox.Decrypt(s.masterKey, encrypted)
	if err != nil {
		return c, false, err
	}
	if err = json.Unmarshal(raw, &c); err != nil {
		return c, false, err
	}
	return c, len(c.ID) > 0, nil
}

// verifiedWebAuthnCredentials lists the user's finished passkeys so a device
// that is already registered is not offered again.
func (s *Server) verifiedWebAuthnCredentials(ctx context.Context, tx pgx.Tx, userID string) ([]protocol.CredentialDescriptor, error) {
	rows, err := tx.Query(ctx, `SELECT secret_encrypted FROM auth.mfa_factors WHERE user_id=$1 AND factor_type='webauthn' AND status='verified'`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protocol.CredentialDescriptor
	for rows.Next() {
		var encrypted []byte
		if err := rows.Scan(&encrypted); err != nil {
			return nil, err
		}
		c, ok, err := s.openCredential(encrypted)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, protocol.CredentialDescriptor{Type: protocol.PublicKeyCredentialType, CredentialID: c.ID, Transport: c.Transport})
		}
	}
	return out, rows.Err()
}

// authWebAuthnEnroll starts registering a passkey. The factor stays
// "unverified" until the browser's response is verified.
func (s *Server) authWebAuthnEnroll(w http.ResponseWriter, r *http.Request, p project, claims keys.Claims, req mfaRequest) {
	req.Friendly = strings.TrimSpace(req.Friendly)
	if len(req.Friendly) > 128 || strings.ContainsAny(req.Friendly, "\r\n\x00") {
		writeAPIError(w, httpError(http.StatusBadRequest, "invalid friendly_name"))
		return
	}
	wa, err := webauthnFor(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	placeholder, err := s.sealCredential(webauthn.Credential{})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	factorID, err := auth.UUID()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	challengeID, err := auth.UUID()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	var creation *protocol.CredentialCreation
	expires := time.Now().Add(webauthnChallengeTTL)
	err = s.adminTx(r.Context(), p, func(tx pgx.Tx) error {
		var email string
		var count int
		if err := tx.QueryRow(r.Context(), `SELECT COALESCE(email,username,'') FROM auth.users WHERE id=$1`, claims.Subject).Scan(&email); err != nil {
			return err
		}
		if err := stepUpForNewFactor(r.Context(), tx, claims, ""); err != nil {
			return err
		}
		if err := dropStaleUnverifiedFactors(r.Context(), tx, claims.Subject); err != nil {
			return err
		}
		if err := tx.QueryRow(r.Context(), `SELECT count(*) FROM auth.mfa_factors WHERE user_id=$1`, claims.Subject).Scan(&count); err != nil {
			return err
		}
		if count >= 10 {
			return httpError(http.StatusUnprocessableEntity, "too many MFA factors")
		}
		exclude, err := s.verifiedWebAuthnCredentials(r.Context(), tx, claims.Subject)
		if err != nil {
			return err
		}
		var session *webauthn.SessionData
		creation, session, err = wa.BeginRegistration(newWAUser(claims.Subject, email), webauthn.WithExclusions(exclude))
		if err != nil {
			return err
		}
		sessionJSON, err := json.Marshal(session)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(r.Context(), `INSERT INTO auth.mfa_factors(id,user_id,factor_type,friendly_name,secret_encrypted) VALUES($1,$2,'webauthn',NULLIF($3,''),$4)`, factorID, claims.Subject, req.Friendly, placeholder); err != nil {
			if strings.Contains(err.Error(), "unique") {
				return httpError(http.StatusUnprocessableEntity, "friendly_name is already used")
			}
			return err
		}
		_, err = tx.Exec(r.Context(), `INSERT INTO auth.mfa_challenges(id,factor_id,user_id,expires_at,webauthn_session) VALUES($1,$2,$3,$4,$5)`, challengeID, factorID, claims.Subject, expires, sessionJSON)
		return err
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": factorID, "type": factorTypeWebAuthn, "friendly_name": req.Friendly,
		"challenge_id": challengeID, "expires_at": expires.UTC().Format(time.RFC3339Nano),
		// The inner options object, in the JSON shape browser helpers such as
		// @simplewebauthn/browser expect.
		"webauthn": map[string]any{"credential_creation_options": creation.Response},
	})
}

// webauthnChallengeTx starts a passkey sign-in check for a finished factor.
func (s *Server) webauthnChallengeTx(r *http.Request, tx pgx.Tx, userID, factorID, status, challengeID string, expires time.Time) (*protocol.CredentialAssertion, error) {
	if status != "verified" {
		return nil, httpError(http.StatusUnprocessableEntity, "finish registering this passkey first")
	}
	wa, err := webauthnFor(r)
	if err != nil {
		return nil, err
	}
	var encrypted []byte
	var email string
	if err = tx.QueryRow(r.Context(), `SELECT f.secret_encrypted,COALESCE(u.email,u.username,'') FROM auth.mfa_factors f JOIN auth.users u ON u.id=f.user_id WHERE f.id=$1 AND f.user_id=$2`, factorID, userID).Scan(&encrypted, &email); err != nil {
		return nil, err
	}
	cred, ok, err := s.openCredential(encrypted)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, httpError(http.StatusUnprocessableEntity, "this passkey has no saved credential")
	}
	assertion, session, err := wa.BeginLogin(newWAUser(userID, email, cred), webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		return nil, err
	}
	sessionJSON, err := json.Marshal(session)
	if err != nil {
		return nil, err
	}
	if _, err = tx.Exec(r.Context(), `INSERT INTO auth.mfa_challenges(id,factor_id,user_id,expires_at,webauthn_session) VALUES($1,$2,$3,$4,$5)`, challengeID, factorID, userID, expires, sessionJSON); err != nil {
		return nil, err
	}
	return assertion, nil
}

// authWebAuthnVerify finishes either a registration (factor still unverified)
// or a sign-in check (factor verified) and upgrades the session to aal2.
func (s *Server) authWebAuthnVerify(w http.ResponseWriter, r *http.Request, p project, claims keys.Claims, req mfaRequest) {
	if req.ChallengeID == "" || len(req.Credential) == 0 || len(req.Credential) > maxWebAuthnBodyField {
		writeAPIError(w, httpError(http.StatusBadRequest, "challenge_id and credential are required"))
		return
	}
	wa, err := webauthnFor(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	factorID := r.PathValue("id")
	var session map[string]any
	var ended []string
	err = s.adminTx(r.Context(), p, func(tx pgx.Tx) error {
		var encrypted, sessionJSON []byte
		var expires time.Time
		var verified *time.Time
		var status, email string
		err := tx.QueryRow(r.Context(), `SELECT f.secret_encrypted,f.status,c.expires_at,c.verified_at,c.webauthn_session,COALESCE(u.email,u.username,'')
FROM auth.mfa_challenges c
JOIN auth.mfa_factors f ON f.id=c.factor_id
JOIN auth.users u ON u.id=f.user_id
WHERE c.id=$1 AND c.factor_id=$2 AND c.user_id=$3 AND f.factor_type='webauthn'
FOR UPDATE OF c,f`, req.ChallengeID, factorID, claims.Subject).Scan(&encrypted, &status, &expires, &verified, &sessionJSON, &email)
		if err != nil || verified != nil || !expires.After(time.Now()) || len(sessionJSON) == 0 {
			return httpError(http.StatusBadRequest, "invalid or expired MFA challenge")
		}
		var waSession webauthn.SessionData
		if err = json.Unmarshal(sessionJSON, &waSession); err != nil {
			return httpError(http.StatusBadRequest, "invalid or expired MFA challenge")
		}
		stored, haveCredential, err := s.openCredential(encrypted)
		if err != nil {
			return err
		}

		var finished *webauthn.Credential
		if status == "verified" {
			if !haveCredential {
				return httpError(http.StatusBadRequest, "invalid passkey")
			}
			parsed, err := protocol.ParseCredentialRequestResponseBytes(req.Credential)
			if err != nil {
				return httpError(http.StatusBadRequest, "invalid passkey response")
			}
			finished, err = wa.ValidateLogin(newWAUser(claims.Subject, email, stored), waSession, parsed)
			if err != nil {
				return httpError(http.StatusBadRequest, "invalid passkey")
			}
			// A counter that went backwards means the authenticator may have been cloned.
			if finished.Authenticator.CloneWarning {
				return httpError(http.StatusBadRequest, "invalid passkey")
			}
		} else {
			if err := stepUpForNewFactor(r.Context(), tx, claims, factorID); err != nil {
				return err
			}
			parsed, err := protocol.ParseCredentialCreationResponseBytes(req.Credential)
			if err != nil {
				return httpError(http.StatusBadRequest, "invalid passkey response")
			}
			finished, err = wa.CreateCredential(newWAUser(claims.Subject, email), waSession, parsed)
			if err != nil {
				return httpError(http.StatusBadRequest, "invalid passkey")
			}
			// The same authenticator must not be registered twice for one user.
			taken, err := s.verifiedWebAuthnCredentials(r.Context(), tx, claims.Subject)
			if err != nil {
				return err
			}
			for _, existing := range taken {
				if string(existing.CredentialID) == string(finished.ID) {
					return httpError(http.StatusUnprocessableEntity, "this passkey is already registered")
				}
			}
		}
		sealed, err := s.sealCredential(*finished)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(r.Context(), `UPDATE auth.mfa_challenges SET verified_at=now() WHERE id=$1`, req.ChallengeID); err != nil {
			return err
		}
		if _, err = tx.Exec(r.Context(), `UPDATE auth.mfa_factors SET status='verified',secret_encrypted=$1,last_used_counter=$2,updated_at=now() WHERE id=$3`, sealed, int64(finished.Authenticator.SignCount), factorID); err != nil {
			return err
		}
		session, err = s.issueSession(r.Context(), p, tx, claims.Subject, email, "aal2", factorTypeWebAuthn, "")
		if err != nil {
			return err
		}
		sessionID := cSessionID(claims)
		if sessionID == "" {
			return httpError(http.StatusBadRequest, "invalid JWT session")
		}
		ended, err = revokeSession(r.Context(), tx, sessionID, claims.Subject)
		return err
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	s.endSessions(p.id, claims.Subject, ended)
	writeJSON(w, http.StatusOK, session)
}
