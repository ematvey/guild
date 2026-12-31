package machines

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
)

const runnerTokenPrefix = "guild-runner."

type runnerTokenClaims struct {
	OrgID     string `json:"org_id"`
	MachineID string `json:"machine_id"`
}

// MintRunnerToken mints an HMAC-signed machine-scoped credential restricted to
// runner operations (WebSocket machine attachment and telemetry) for (orgID, machineID).
func MintRunnerToken(secret, orgID, machineID string) (string, error) {
	if secret == "" {
		return "", errors.New("missing runner signing secret")
	}
	orgID = strings.TrimSpace(orgID)
	machineID = strings.TrimSpace(machineID)
	if orgID == "" || machineID == "" {
		return "", errors.New("org_id and machine_id are required")
	}
	payloadJSON, err := json.Marshal(runnerTokenClaims{
		OrgID:     orgID,
		MachineID: machineID,
	})
	if err != nil {
		return "", err
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(payloadJSON)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(runnerTokenPrefix + payloadB64))
	sigB64 := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return runnerTokenPrefix + payloadB64 + "." + sigB64, nil
}

// VerifyRunnerToken verifies an Authorization header (or raw token) carrying a
// machine-scoped runner token and returns its bound (orgID, machineID).
func VerifyRunnerToken(secret, authHeader string) (orgID, machineID string, ok bool) {
	if secret == "" {
		return "", "", false
	}
	tok := strings.TrimSpace(authHeader)
	if len(tok) >= 7 && strings.EqualFold(tok[:7], "bearer ") {
		tok = strings.TrimSpace(tok[7:])
	}
	if !strings.HasPrefix(tok, runnerTokenPrefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(tok, runnerTokenPrefix)
	payloadB64, sigB64, found := strings.Cut(rest, ".")
	if !found || payloadB64 == "" || sigB64 == "" || strings.Contains(sigB64, ".") {
		return "", "", false
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return "", "", false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(runnerTokenPrefix + payloadB64))
	if !hmac.Equal(gotSig, mac.Sum(nil)) {
		return "", "", false
	}
	payloadJSON, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return "", "", false
	}
	var claims runnerTokenClaims
	if err := json.Unmarshal(payloadJSON, &claims); err != nil {
		return "", "", false
	}
	if claims.OrgID == "" || claims.MachineID == "" {
		return "", "", false
	}
	return claims.OrgID, claims.MachineID, true
}
