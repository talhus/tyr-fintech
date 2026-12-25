package jwtPkg

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func unsetEnv(t *testing.T, key string) {
	t.Helper()
	prev, existed := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("failed to unset env %q: %v", key, err)
	}
	t.Cleanup(func() {
		if existed {
			_ = os.Setenv(key, prev)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

func TestGenerateAndVerifyToken_Roundtrip(t *testing.T) {
	t.Setenv("JWT_SECRET", "super-secret-test-key-32-bytes!!")

	const userID = "user-12345"
	before := time.Now()
	token, err := GenerateToken(userID)
	after := time.Now()
	if err != nil {
		t.Fatalf("GenerateToken(%q) returned unexpected error: %v", userID, err)
	}
	if token == "" {
		t.Fatal("GenerateToken returned empty token")
	}

	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("expected JWT with 3 segments, got %d: %q", len(parts), token)
	}
	for i, part := range parts {
		if part == "" {
			t.Fatalf("JWT segment %d is empty in token %q", i, token)
		}
	}

	claims, err := VerifyToken(token)
	if err != nil {
		t.Fatalf("VerifyToken returned unexpected error: %v", err)
	}
	if claims == nil {
		t.Fatal("VerifyToken returned nil claims with nil error")
	}

	if claims.UserID != userID {
		t.Errorf("claims.UserID = %q, want %q", claims.UserID, userID)
	}
	if claims.Issuer != "tyr-fintech" {
		t.Errorf("claims.Issuer = %q, want %q", claims.Issuer, "tyr-fintech")
	}
	if claims.ExpiresAt == nil {
		t.Fatal("claims.ExpiresAt is nil")
	}
	if claims.IssuedAt == nil {
		t.Fatal("claims.IssuedAt is nil")
	}
	if claims.NotBefore == nil {
		t.Fatal("claims.NotBefore is nil")
	}

	// jwt.NewNumericDate truncates timestamps to whole seconds.
	minTime := time.Unix(before.Unix(), 0)
	maxTime := time.Unix(after.Unix(), 0)

	if claims.IssuedAt.Time.Before(minTime) || claims.IssuedAt.Time.After(maxTime) {
		t.Errorf("claims.IssuedAt = %v, want between %v and %v", claims.IssuedAt.Time, minTime, maxTime)
	}
	if claims.NotBefore.Time.Before(minTime) || claims.NotBefore.Time.After(maxTime) {
		t.Errorf("claims.NotBefore = %v, want between %v and %v", claims.NotBefore.Time, minTime, maxTime)
	}

	// GenerateToken calls time.Now() separately for ExpiresAt and IssuedAt, so allow small drift.
	expDiff := claims.ExpiresAt.Time.Sub(claims.IssuedAt.Time)
	const wantExp = 24 * time.Hour
	const tolerance = 2 * time.Second
	if expDiff < wantExp-tolerance || expDiff > wantExp+tolerance {
		t.Errorf("ExpiresAt - IssuedAt = %v, want ~%v (±%v)", expDiff, wantExp, tolerance)
	}
}

func TestVerifyToken_WrongSecret(t *testing.T) {
	t.Setenv("JWT_SECRET", "original-secret-value")

	token, err := GenerateToken("user-abc")
	if err != nil {
		t.Fatalf("GenerateToken returned unexpected error: %v", err)
	}

	wrongSecrets := []struct {
		name   string
		secret string
	}{
		{name: "completely different", secret: "completely-different-secret"},
		{name: "single char difference", secret: "original-secret-valuE"},
		{name: "prefix only", secret: "original-secret"},
		{name: "extra suffix", secret: "original-secret-value-extra"},
		{name: "empty secret", secret: ""},
	}

	for _, tc := range wrongSecrets {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("JWT_SECRET", tc.secret)
			claims, err := VerifyToken(token)
			if err == nil {
				t.Fatalf("expected error for wrong secret %q, got nil (claims=%+v)", tc.secret, claims)
			}
			if claims != nil {
				t.Errorf("expected nil claims on error, got %+v", claims)
			}
			if !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
				t.Errorf("expected ErrTokenSignatureInvalid, got %v", err)
			}
		})
	}
}

func TestVerifyToken_TamperedToken(t *testing.T) {
	t.Setenv("JWT_SECRET", "tamper-detection-secret-key")

	validToken, err := GenerateToken("normal-user")
	if err != nil {
		t.Fatalf("GenerateToken returned unexpected error: %v", err)
	}

	parts := strings.Split(validToken, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 JWT parts, got %d", len(parts))
	}

	tamperJSONSegment := func(t *testing.T, seg string, mutate func(map[string]any)) string {
		t.Helper()
		raw, err := base64.RawURLEncoding.DecodeString(seg)
		if err != nil {
			t.Fatalf("failed to decode segment: %v", err)
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("failed to unmarshal segment JSON: %v", err)
		}
		mutate(obj)
		out, err := json.Marshal(obj)
		if err != nil {
			t.Fatalf("failed to marshal mutated segment JSON: %v", err)
		}
		return base64.RawURLEncoding.EncodeToString(out)
	}

	// Flip the first character of the signature so a significant data bit (not base64 padding) changes.
	flippedSig := []byte(parts[2])
	if flippedSig[0] == 'A' {
		flippedSig[0] = 'B'
	} else {
		flippedSig[0] = 'A'
	}

	cases := []struct {
		name  string
		token string
	}{
		{
			name: "tampered payload user_id",
			token: parts[0] + "." + tamperJSONSegment(t, parts[1], func(m map[string]any) {
				m["user_id"] = "admin-user"
			}) + "." + parts[2],
		},
		{
			name: "tampered payload exp",
			token: parts[0] + "." + tamperJSONSegment(t, parts[1], func(m map[string]any) {
				m["exp"] = time.Now().Add(365 * 24 * time.Hour).Unix()
			}) + "." + parts[2],
		},
		{
			name:  "tampered signature flipped byte",
			token: parts[0] + "." + parts[1] + "." + string(flippedSig),
		},
		{
			name:  "truncated signature",
			token: parts[0] + "." + parts[1] + "." + parts[2][:len(parts[2])-4],
		},
		{
			name:  "stripped signature",
			token: parts[0] + "." + parts[1] + ".",
		},
		{
			name: "tampered header alg none",
			token: tamperJSONSegment(t, parts[0], func(m map[string]any) {
				m["alg"] = "none"
			}) + "." + parts[1] + "." + parts[2],
		},
		{
			name:  "extra trailing segment",
			token: validToken + ".extra",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claims, err := VerifyToken(tc.token)
			if err == nil {
				t.Fatalf("expected error for %s, got nil (claims=%+v)", tc.name, claims)
			}
			if claims != nil {
				t.Errorf("expected nil claims for %s, got %+v", tc.name, claims)
			}
		})
	}
}

func TestVerifyToken_MalformedAndEmpty(t *testing.T) {
	t.Setenv("JWT_SECRET", "malformed-test-secret")

	validToken, err := GenerateToken("user-valid")
	if err != nil {
		t.Fatalf("GenerateToken returned unexpected error: %v", err)
	}

	cases := []struct {
		name  string
		token string
	}{
		{name: "empty string", token: ""},
		{name: "whitespace only", token: "   \t\n  "},
		{name: "plain text", token: "not-a-jwt"},
		{name: "two segments", token: "header.payload"},
		{name: "three garbage segments", token: "a.b.c"},
		{name: "four segments", token: "a.b.c.d"},
		{name: "two dots only", token: ".."},
		{name: "bearer prefix included", token: "Bearer " + validToken},
		{name: "trailing whitespace", token: validToken + " "},
		{name: "leading whitespace", token: " " + validToken},
		{name: "invalid payload json", token: base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + ".invalid-json.sig"},
		{name: "binary bytes", token: "\x00\x01\x02"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claims, err := VerifyToken(tc.token)
			if err == nil {
				t.Fatalf("expected error for %s (%q), got nil (claims=%+v)", tc.name, tc.token, claims)
			}
			if claims != nil {
				t.Errorf("expected nil claims for %s, got %+v", tc.name, claims)
			}
		})
	}
}

func TestVerifyToken_ExpiredToken(t *testing.T) {
	const secret = "expiry-test-secret-key"
	t.Setenv("JWT_SECRET", secret)

	cases := []struct {
		name string
		ago  time.Duration
	}{
		{name: "expired 5 seconds ago", ago: 5 * time.Second},
		{name: "expired 1 hour ago", ago: time.Hour},
		{name: "expired 365 days ago", ago: 365 * 24 * time.Hour},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			claims := MyCustomClaims{
				UserID: "expired-user",
				RegisteredClaims: jwt.RegisteredClaims{
					ExpiresAt: jwt.NewNumericDate(now.Add(-tc.ago)),
					IssuedAt:  jwt.NewNumericDate(now.Add(-tc.ago - time.Hour)),
					NotBefore: jwt.NewNumericDate(now.Add(-tc.ago - time.Hour)),
					Issuer:    "tyr-fintech",
				},
			}
			tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
			ss, err := tok.SignedString([]byte(secret))
			if err != nil {
				t.Fatalf("failed to sign expired token: %v", err)
			}

			got, err := VerifyToken(ss)
			if err == nil {
				t.Fatalf("expected error for expired token, got nil (claims=%+v)", got)
			}
			if got != nil {
				t.Errorf("expected nil claims for expired token, got %+v", got)
			}
			if !errors.Is(err, jwt.ErrTokenExpired) {
				t.Errorf("expected ErrTokenExpired, got %v", err)
			}
		})
	}
}

func TestVerifyToken_NotYetValidToken(t *testing.T) {
	const secret = "nbf-test-secret-key"
	t.Setenv("JWT_SECRET", secret)

	now := time.Now()
	claims := MyCustomClaims{
		UserID: "future-user",
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(now.Add(2 * time.Hour)),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now.Add(time.Hour)),
			Issuer:    "tyr-fintech",
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	ss, err := tok.SignedString([]byte(secret))
	if err != nil {
		t.Fatalf("failed to sign future token: %v", err)
	}

	got, err := VerifyToken(ss)
	if err == nil {
		t.Fatalf("expected error for not-yet-valid token, got nil (claims=%+v)", got)
	}
	if got != nil {
		t.Errorf("expected nil claims for not-yet-valid token, got %+v", got)
	}
	if !errors.Is(err, jwt.ErrTokenNotValidYet) {
		t.Errorf("expected ErrTokenNotValidYet, got %v", err)
	}
}

func TestVerifyToken_NonHMACSigningMethodRejected(t *testing.T) {
	t.Setenv("JWT_SECRET", "alg-confusion-test-secret")

	now := time.Now()
	makeClaims := func() MyCustomClaims {
		return MyCustomClaims{
			UserID: "attacker",
			RegisteredClaims: jwt.RegisteredClaims{
				ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
				IssuedAt:  jwt.NewNumericDate(now),
				NotBefore: jwt.NewNumericDate(now),
				Issuer:    "tyr-fintech",
			},
		}
	}

	t.Run("alg none", func(t *testing.T) {
		tok := jwt.NewWithClaims(jwt.SigningMethodNone, makeClaims())
		ss, err := tok.SignedString(jwt.UnsafeAllowNoneSignatureType)
		if err != nil {
			t.Fatalf("failed to sign none token: %v", err)
		}

		got, err := VerifyToken(ss)
		if err == nil {
			t.Fatalf("expected error for alg=none token, got nil (claims=%+v)", got)
		}
		if got != nil {
			t.Errorf("expected nil claims for alg=none token, got %+v", got)
		}
		if !strings.Contains(err.Error(), "unexpected signing method") {
			t.Errorf("expected error mentioning unexpected signing method, got %v", err)
		}
	})

	t.Run("alg ES256", func(t *testing.T) {
		privKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("failed to generate ECDSA key: %v", err)
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodES256, makeClaims())
		ss, err := tok.SignedString(privKey)
		if err != nil {
			t.Fatalf("failed to sign ES256 token: %v", err)
		}

		got, err := VerifyToken(ss)
		if err == nil {
			t.Fatalf("expected error for alg=ES256 token, got nil (claims=%+v)", got)
		}
		if got != nil {
			t.Errorf("expected nil claims for alg=ES256 token, got %+v", got)
		}
		if !strings.Contains(err.Error(), "unexpected signing method") {
			t.Errorf("expected error mentioning unexpected signing method, got %v", err)
		}
	})
}

func TestVerifyToken_OtherHMACMethodAccepted(t *testing.T) {
	// Documents current behavior: VerifyToken checks *jwt.SigningMethodHMAC rather
	// than pinning HS256 specifically, so HS512 with the same secret is accepted.
	const secret = "hmac-family-secret-key"
	t.Setenv("JWT_SECRET", secret)

	now := time.Now()
	claims := MyCustomClaims{
		UserID: "hs512-user",
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			Issuer:    "tyr-fintech",
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS512, claims)
	ss, err := tok.SignedString([]byte(secret))
	if err != nil {
		t.Fatalf("failed to sign HS512 token: %v", err)
	}

	got, err := VerifyToken(ss)
	if err != nil {
		t.Fatalf("expected HS512 token to verify under *jwt.SigningMethodHMAC check, got err: %v", err)
	}
	if got.UserID != "hs512-user" {
		t.Errorf("claims.UserID = %q, want %q", got.UserID, "hs512-user")
	}
}

func TestGenerateAndVerifyToken_EdgeUserIDs(t *testing.T) {
	t.Setenv("JWT_SECRET", "edge-userid-secret-key")

	// Empty userID is currently accepted by GenerateToken and roundtrips cleanly.
	cases := []struct {
		name   string
		userID string
	}{
		{name: "empty userID", userID: ""},
		{name: "whitespace userID", userID: "   "},
		{name: "unicode userID", userID: "user-日本語-🔐"},
		{name: "large userID", userID: strings.Repeat("a", 4096)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			token, err := GenerateToken(tc.userID)
			if err != nil {
				t.Fatalf("GenerateToken(%q) returned unexpected error: %v", tc.name, err)
			}
			claims, err := VerifyToken(token)
			if err != nil {
				t.Fatalf("VerifyToken returned unexpected error for %s: %v", tc.name, err)
			}
			if claims.UserID != tc.userID {
				t.Errorf("claims.UserID mismatch: got len=%d, want len=%d", len(claims.UserID), len(tc.userID))
			}
			if claims.Issuer != "tyr-fintech" {
				t.Errorf("claims.Issuer = %q, want %q", claims.Issuer, "tyr-fintech")
			}
			if claims.ExpiresAt == nil || claims.IssuedAt == nil || claims.NotBefore == nil {
				t.Errorf("expected non-nil ExpiresAt/IssuedAt/NotBefore, got %+v", claims.RegisteredClaims)
			}
		})
	}
}

func TestGenerateAndVerifyToken_EmptyOrUnsetSecretBehavior(t *testing.T) {
	// Documents current behavior: JWT_SECRET is not validated for emptiness, so
	// tokens signed when JWT_SECRET is unset/empty can be verified with an empty key.
	t.Run("unset secret", func(t *testing.T) {
		unsetEnv(t, "JWT_SECRET")

		token, err := GenerateToken("user-no-secret")
		if err != nil {
			t.Fatalf("GenerateToken returned unexpected error with unset secret: %v", err)
		}
		claims, err := VerifyToken(token)
		if err != nil {
			t.Fatalf("VerifyToken returned unexpected error with unset secret: %v", err)
		}
		if claims.UserID != "user-no-secret" {
			t.Errorf("claims.UserID = %q, want %q", claims.UserID, "user-no-secret")
		}

		// Non-empty secret must still reject the token signed with empty secret.
		t.Setenv("JWT_SECRET", "real-secret-now")
		if _, err := VerifyToken(token); err == nil {
			t.Error("expected error verifying empty-secret token with non-empty secret")
		}
	})

	t.Run("empty string secret", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "")

		token, err := GenerateToken("user-empty-secret")
		if err != nil {
			t.Fatalf("GenerateToken returned unexpected error with empty secret: %v", err)
		}
		claims, err := VerifyToken(token)
		if err != nil {
			t.Fatalf("VerifyToken returned unexpected error with empty secret: %v", err)
		}
		if claims.UserID != "user-empty-secret" {
			t.Errorf("claims.UserID = %q, want %q", claims.UserID, "user-empty-secret")
		}
	})
}

func TestGenerateAndVerifyToken_ConcurrencyStress(t *testing.T) {
	t.Setenv("JWT_SECRET", "concurrent-stress-test-secret-key!")

	const numGoroutines = 50
	const itersPerGoroutine = 10
	const total = numGoroutines * itersPerGoroutine

	tokens := make([]string, total)
	userIDs := make([]string, total)
	errCh := make(chan error, total)

	var wg sync.WaitGroup
	wg.Add(numGoroutines)

	for g := range numGoroutines {
		go func(goroutineID int) {
			defer wg.Done()
			for i := range itersPerGoroutine {
				idx := goroutineID*itersPerGoroutine + i
				uid := fmt.Sprintf("user-%02d-iter-%02d", goroutineID, i)
				userIDs[idx] = uid

				tok, err := GenerateToken(uid)
				if err != nil {
					errCh <- fmt.Errorf("goroutine %d iter %d GenerateToken failed: %w", goroutineID, i, err)
					continue
				}
				tokens[idx] = tok

				claims, err := VerifyToken(tok)
				if err != nil {
					errCh <- fmt.Errorf("goroutine %d iter %d VerifyToken failed: %w", goroutineID, i, err)
					continue
				}
				if claims.UserID != uid {
					errCh <- fmt.Errorf("goroutine %d iter %d UserID = %q, want %q", goroutineID, i, claims.UserID, uid)
					continue
				}
				if claims.Issuer != "tyr-fintech" {
					errCh <- fmt.Errorf("goroutine %d iter %d Issuer = %q, want %q", goroutineID, i, claims.Issuer, "tyr-fintech")
					continue
				}
				if claims.ExpiresAt == nil || claims.IssuedAt == nil || claims.NotBefore == nil {
					errCh <- fmt.Errorf("goroutine %d iter %d missing date claims", goroutineID, i)
				}
			}
		}(g)
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Error(err)
	}

	// Re-verify all generated tokens sequentially to rule out cross-contamination.
	for i := range total {
		if tokens[i] == "" {
			continue
		}
		claims, err := VerifyToken(tokens[i])
		if err != nil {
			t.Errorf("post-wait VerifyToken[%d] failed: %v", i, err)
			continue
		}
		if claims.UserID != userIDs[i] {
			t.Errorf("post-wait VerifyToken[%d] UserID = %q, want %q", i, claims.UserID, userIDs[i])
		}
	}
}
