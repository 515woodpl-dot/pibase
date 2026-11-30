package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" // TOTP interoperability requires HMAC-SHA-1 by default.
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/515woodpl-dot/pibase/internal/auth"
	"github.com/515woodpl-dot/pibase/internal/keys"
	"github.com/515woodpl-dot/pibase/internal/secretbox"
	"github.com/jackc/pgx/v5"
	qrcode "github.com/skip2/go-qrcode"
)

type mfaRequest struct {
	FactorType  string          `json:"factor_type"`
	Friendly    string          `json:"friendly_name"`
	Issuer      string          `json:"issuer"`
	ChallengeID string          `json:"challenge_id"`
	Code        string          `json:"code"`
	Credential  json.RawMessage `json:"credential"`
}

type mfaFactor struct {
	ID             string     `json:"id"`
	FriendlyName   string     `json:"friendly_name,omitempty"`
	FactorType     string     `json:"factor_type"`
	Status         string     `json:"status"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	LastChallenged *time.Time `json:"last_challenged_at,omitempty"`
}

// stepUpForNewFactor stops a password-only (aal1) session from adding or
// finishing a factor once the user already has a verified one. Otherwise anyone
// who knows the password could register their own factor and reach aal2,
// skipping the real second factor. exceptFactorID is the factor being finished.
func stepUpForNewFactor(ctx context.Context, tx pgx.Tx, claims keys.Claims, exceptFactorID string) error {
	if claims.AAL == "aal2" {
		return nil
	}
	var verified int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM auth.mfa_factors WHERE user_id=$1 AND status='verified' AND id::text<>$2`, claims.Subject, exceptFactorID).Scan(&verified); err != nil {
		return err
	}
	if verified > 0 {
		return httpError(http.StatusUnprocessableEntity, "aal2 session required to add another MFA factor")
	}
	return nil
}

// dropStaleUnverifiedFactors removes enrolments that were started more than a
// day ago and never finished, so abandoned attempts do not fill the 10-factor
// limit.
func dropStaleUnverifiedFactors(ctx context.Context, tx pgx.Tx, userID string) error {
	_, err := tx.Exec(ctx, `DELETE FROM auth.mfa_factors WHERE user_id=$1 AND status='unverified' AND created_at < now() - interval '1 day'`, userID)
	return err
}

func (s *Server) authMFAEnroll(w http.ResponseWriter, r *http.Request) {
	p, claims, err := s.bearerUser(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	var req mfaRequest
	if err = decodeJSON(r, &req); err != nil {
		writeAPIError(w, err)
		return
	}
	if req.FactorType == factorTypeWebAuthn {
		s.authWebAuthnEnroll(w, r, p, claims, req)
		return
	}
	if req.FactorType != "totp" {
		writeAPIError(w, httpError(http.StatusBadRequest, "only totp and webauthn MFA factors are supported"))
		return
	}
	req.Friendly = strings.TrimSpace(req.Friendly)
	if len(req.Friendly) > 128 || strings.ContainsAny(req.Friendly, "\r\n\x00") {
		writeAPIError(w, httpError(http.StatusBadRequest, "invalid friendly_name"))
		return
	}
	issuer := strings.TrimSpace(req.Issuer)
	if issuer == "" {
		issuer = "pibase"
	}
	if len(issuer) > 64 || strings.ContainsAny(issuer, "\r\n\x00") {
		writeAPIError(w, httpError(http.StatusBadRequest, "invalid issuer"))
		return
	}
	secretBytes := make([]byte, 20)
	if _, err = rand.Read(secretBytes); err != nil {
		writeAPIError(w, err)
		return
	}
	secret := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secretBytes)
	encrypted, err := secretbox.Encrypt(s.masterKey, []byte(secret))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	id, err := auth.UUID()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	var email string
	err = s.adminTx(r.Context(), p, func(tx pgx.Tx) error {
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
		_, err := tx.Exec(r.Context(), `INSERT INTO auth.mfa_factors(id,user_id,factor_type,friendly_name,secret_encrypted) VALUES($1,$2,'totp',NULLIF($3,''),$4)`, id, claims.Subject, req.Friendly, encrypted)
		if err != nil && strings.Contains(err.Error(), "unique") {
			return httpError(http.StatusUnprocessableEntity, "friendly_name is already used")
		}
		return err
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	uri := "otpauth://totp/" + url.PathEscape(issuer+":"+email) + "?secret=" + url.QueryEscape(secret) + "&issuer=" + url.QueryEscape(issuer)
	qr, err := qrcode.New(uri, qrcode.Medium)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": id, "type": "totp", "friendly_name": req.Friendly,
		"totp": map[string]string{
			"secret": secret, "uri": uri,
			// auth-js prepends its own data:image/svg+xml URI prefix.
			"qr_code": qrSVG(qr.Bitmap()),
		},
	})
}

func qrSVG(bitmap [][]bool) string {
	size := len(bitmap)
	var svg strings.Builder
	svg.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 `)
	svg.WriteString(strconv.Itoa(size))
	svg.WriteByte(' ')
	svg.WriteString(strconv.Itoa(size))
	svg.WriteString(`" shape-rendering="crispEdges"><rect width="100%" height="100%" fill="white"/><path fill="black" d="`)
	for y, row := range bitmap {
		for x, set := range row {
			if !set {
				continue
			}
			svg.WriteByte('M')
			svg.WriteString(strconv.Itoa(x))
			svg.WriteByte(' ')
			svg.WriteString(strconv.Itoa(y))
			svg.WriteString("h1v1h-1z")
		}
	}
	svg.WriteString(`"/></svg>`)
	return svg.String()
}

func (s *Server) authMFAChallenge(w http.ResponseWriter, r *http.Request) {
	p, claims, err := s.bearerUser(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err = s.enforceAuthRate(p, r, claims.Subject); err != nil {
		writeAPIError(w, err)
		return
	}
	factorID := r.PathValue("id")
	challengeID, err := auth.UUID()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	expires := time.Now().Add(5 * time.Minute)
	var assertion any
	err = s.adminTx(r.Context(), p, func(tx pgx.Tx) error {
		var factorType, factorStatus string
		if err := tx.QueryRow(r.Context(), `SELECT factor_type,status FROM auth.mfa_factors WHERE id=$1 AND user_id=$2`, factorID, claims.Subject).Scan(&factorType, &factorStatus); err != nil {
			return httpError(http.StatusNotFound, "MFA factor not found")
		}
		// TOTP challenges carry no server nonce, so retaining more than the
		// newest challenge adds no value and permits needless table growth.
		if _, err := tx.Exec(r.Context(), `DELETE FROM auth.mfa_challenges WHERE factor_id=$1`, factorID); err != nil {
			return err
		}
		if _, err := tx.Exec(r.Context(), `UPDATE auth.mfa_factors SET last_challenged_at=now(),updated_at=now() WHERE id=$1`, factorID); err != nil {
			return err
		}
		if factorType == factorTypeWebAuthn {
			challenge, err := s.webauthnChallengeTx(r, tx, claims.Subject, factorID, factorStatus, challengeID, expires)
			if err != nil {
				return err
			}
			assertion = challenge.Response
			return nil
		}
		_, err := tx.Exec(r.Context(), `INSERT INTO auth.mfa_challenges(id,factor_id,user_id,expires_at) VALUES($1,$2,$3,$4)`, challengeID, factorID, claims.Subject, expires)
		return err
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	response := map[string]any{"id": challengeID, "expires_at": expires.UTC().Format(time.RFC3339Nano)}
	if assertion != nil {
		response["webauthn"] = map[string]any{"credential_request_options": assertion}
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) authMFAVerify(w http.ResponseWriter, r *http.Request) {
	p, claims, err := s.bearerUser(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err = s.enforceAuthRate(p, r, claims.Subject); err != nil {
		writeAPIError(w, err)
		return
	}
	var req mfaRequest
	if err = decodeJSON(r, &req); err != nil {
		writeAPIError(w, err)
		return
	}
	if len(req.Credential) > 0 {
		s.authWebAuthnVerify(w, r, p, claims, req)
		return
	}
	if req.ChallengeID == "" || len(req.Code) != 6 {
		writeAPIError(w, httpError(http.StatusBadRequest, "challenge_id and six-digit code are required"))
		return
	}
	factorID := r.PathValue("id")
	var session map[string]any
	var ended []string
	err = s.adminTx(r.Context(), p, func(tx pgx.Tx) error {
		var encrypted []byte
		var expires time.Time
		var verified *time.Time
		var lastCounter *int64
		var email, status string
		err := tx.QueryRow(r.Context(), `SELECT f.secret_encrypted,c.expires_at,c.verified_at,f.last_used_counter,COALESCE(u.email,''),f.status
FROM auth.mfa_challenges c
JOIN auth.mfa_factors f ON f.id=c.factor_id
JOIN auth.users u ON u.id=f.user_id
WHERE c.id=$1 AND c.factor_id=$2 AND c.user_id=$3 AND f.factor_type='totp'
FOR UPDATE OF c,f`, req.ChallengeID, factorID, claims.Subject).Scan(&encrypted, &expires, &verified, &lastCounter, &email, &status)
		if err != nil || verified != nil || !expires.After(time.Now()) {
			return httpError(http.StatusBadRequest, "invalid or expired MFA challenge")
		}
		if status != "verified" {
			if err := stepUpForNewFactor(r.Context(), tx, claims, factorID); err != nil {
				return err
			}
		}
		secret, err := secretbox.Decrypt(s.masterKey, encrypted)
		if err != nil {
			return err
		}
		counter, ok := verifyTOTP(string(secret), req.Code, time.Now())
		if !ok || (lastCounter != nil && counter <= *lastCounter) {
			return httpError(http.StatusBadRequest, "invalid TOTP code")
		}
		if _, err = tx.Exec(r.Context(), `UPDATE auth.mfa_challenges SET verified_at=now() WHERE id=$1`, req.ChallengeID); err != nil {
			return err
		}
		if _, err = tx.Exec(r.Context(), `UPDATE auth.mfa_factors SET status='verified',last_used_counter=$1,updated_at=now() WHERE id=$2`, counter, factorID); err != nil {
			return err
		}
		session, err = s.issueSession(r.Context(), p, tx, claims.Subject, email, "aal2", "totp", "")
		if err != nil {
			return err
		}
		// Revoke only the aal1 session that was just elevated, not all sessions.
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

func (s *Server) authMFAUnenroll(w http.ResponseWriter, r *http.Request) {
	p, claims, err := s.bearerUser(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	factorID := r.PathValue("id")
	err = s.adminTx(r.Context(), p, func(tx pgx.Tx) error {
		var status string
		if err := tx.QueryRow(r.Context(), `SELECT status FROM auth.mfa_factors WHERE id=$1 AND user_id=$2`, factorID, claims.Subject).Scan(&status); err != nil {
			return httpError(http.StatusNotFound, "MFA factor not found")
		}
		if status == "verified" && claims.AAL != "aal2" {
			return httpError(http.StatusUnprocessableEntity, "aal2 session required to remove a verified factor")
		}
		_, err := tx.Exec(r.Context(), `DELETE FROM auth.mfa_factors WHERE id=$1 AND user_id=$2`, factorID, claims.Subject)
		return err
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": factorID})
}

func loadMFAFactors(ctx context.Context, tx pgx.Tx, userID string) ([]mfaFactor, error) {
	rows, err := tx.Query(ctx, `SELECT id,COALESCE(friendly_name,''),factor_type,status,created_at,updated_at,last_challenged_at FROM auth.mfa_factors WHERE user_id=$1 ORDER BY created_at,id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	factors := make([]mfaFactor, 0)
	for rows.Next() {
		var factor mfaFactor
		if err := rows.Scan(&factor.ID, &factor.FriendlyName, &factor.FactorType, &factor.Status, &factor.CreatedAt, &factor.UpdatedAt, &factor.LastChallenged); err != nil {
			return nil, err
		}
		factors = append(factors, factor)
	}
	return factors, rows.Err()
}

func verifyTOTP(secret, code string, now time.Time) (int64, bool) {
	current := now.Unix() / 30
	for offset := int64(-1); offset <= 1; offset++ {
		counter := current + offset
		if counter < 0 {
			continue
		}
		expected, err := totpCode(secret, counter)
		if err == nil && subtle.ConstantTimeCompare([]byte(expected), []byte(code)) == 1 {
			return counter, true
		}
	}
	return 0, false
}

func totpCode(secret string, counter int64) (string, error) {
	decoded, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(secret))
	if err != nil || len(decoded) < 16 || counter < 0 {
		return "", fmt.Errorf("invalid TOTP secret or counter")
	}
	var message [8]byte
	binary.BigEndian.PutUint64(message[:], uint64(counter))
	mac := hmac.New(sha1.New, decoded)
	_, _ = mac.Write(message[:])
	digest := mac.Sum(nil)
	index := digest[len(digest)-1] & 0x0f
	value := (uint32(digest[index])&0x7f)<<24 | uint32(digest[index+1])<<16 | uint32(digest[index+2])<<8 | uint32(digest[index+3])
	return fmt.Sprintf("%06d", value%1_000_000), nil
}
