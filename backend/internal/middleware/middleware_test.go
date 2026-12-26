package middleware

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/iamtbay/tyr-fintech/internal/metrics"
	"github.com/iamtbay/tyr-fintech/internal/models"
	jwtPkg "github.com/iamtbay/tyr-fintech/pkg/jwt"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
)

func init() {
	gin.SetMode(gin.TestMode)
}

// ---------------------------------------------------------------------------
// Helpers & Mocks
// ---------------------------------------------------------------------------

type mockMerchantRepo struct {
	mu          sync.RWMutex
	byKeyHash   map[string]*models.Merchant
	byID        map[string]*models.Merchant
	errOverride error
	calls       atomic.Int64
	lastKeyHash string
}

func newMockMerchantRepo() *mockMerchantRepo {
	return &mockMerchantRepo{
		byKeyHash: make(map[string]*models.Merchant),
		byID:      make(map[string]*models.Merchant),
	}
}

func (m *mockMerchantRepo) addMerchant(rawAPIKey string, merchant *models.Merchant) string {
	hash := sha256Hex(rawAPIKey)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.byKeyHash[hash] = merchant
	if merchant != nil {
		m.byID[merchant.ID] = merchant
	}
	return hash
}

func (m *mockMerchantRepo) GetMerchantByAPIKeyHash(_ context.Context, keyHash string) (*models.Merchant, error) {
	m.calls.Add(1)
	m.mu.Lock()
	m.lastKeyHash = keyHash
	err := m.errOverride
	merchant, ok := m.byKeyHash[keyHash]
	m.mu.Unlock()

	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("merchant not found or inactive")
	}
	return merchant, nil
}

func (m *mockMerchantRepo) GetMerchantByID(_ context.Context, id string) (*models.Merchant, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.errOverride != nil {
		return nil, m.errOverride
	}
	merchant, ok := m.byID[id]
	if !ok {
		return nil, errors.New("merchant not found")
	}
	return merchant, nil
}

func sha256Hex(input string) string {
	sum := sha256.Sum256([]byte(input))
	return hex.EncodeToString(sum[:])
}

func decodeJSONBody(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("failed to decode JSON body %q: %v", w.Body.String(), err)
	}
	return body
}

func histogramSampleCount(t *testing.T, metricName, method, path string) uint64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("failed to gather prometheus metrics: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != metricName {
			continue
		}
		for _, m := range mf.GetMetric() {
			var gotMethod, gotPath string
			for _, lp := range m.GetLabel() {
				switch lp.GetName() {
				case "method":
					gotMethod = lp.GetValue()
				case "path":
					gotPath = lp.GetValue()
				}
			}
			if gotMethod == method && gotPath == path && m.GetHistogram() != nil {
				return m.GetHistogram().GetSampleCount()
			}
		}
	}
	return 0
}

func signHS256Token(t *testing.T, secret, userID string, expiresAt, notBefore time.Time) string {
	t.Helper()
	claims := jwtPkg.MyCustomClaims{
		UserID: userID,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(expiresAt),
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-time.Minute)),
			NotBefore: jwt.NewNumericDate(notBefore),
			Issuer:    "tyr-fintech",
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	ss, err := tok.SignedString([]byte(secret))
	if err != nil {
		t.Fatalf("failed to sign HS256 token: %v", err)
	}
	return ss
}

func signES256Token(t *testing.T, userID string) string {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate ECDSA key: %v", err)
	}
	claims := jwtPkg.MyCustomClaims{
		UserID: userID,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			NotBefore: jwt.NewNumericDate(time.Now()),
			Issuer:    "tyr-fintech",
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	ss, err := tok.SignedString(priv)
	if err != nil {
		t.Fatalf("failed to sign ES256 token: %v", err)
	}
	return ss
}

// ---------------------------------------------------------------------------
// 1. CORSMiddleware
// ---------------------------------------------------------------------------

func TestCORSMiddleware(t *testing.T) {
	const expectedHeaders = "Content-Type, Content-Length, Accept-Encoding, X-CSRF-Token, Authorization, accept, origin, Cache-Control, X-Requested-With, Idempotency-Key, X-Idempotency-Key, X-TyrFintech-Signature"
	const expectedMethods = "POST, OPTIONS, GET, PUT, DELETE, PATCH"

	tests := []struct {
		name           string
		env            string
		allowedOrigins []string
		method         string
		origin         string
		wantStatus     int
		wantAllowOrig  string
		wantHandlerRun bool
	}{
		// Development mode
		{
			name:           "dev allows localhost:3005",
			env:            "development",
			allowedOrigins: nil,
			method:         http.MethodGet,
			origin:         "http://localhost:3005",
			wantStatus:     http.StatusOK,
			wantAllowOrig:  "http://localhost:3005",
			wantHandlerRun: true,
		},
		{
			name:           "dev allows 127.0.0.1:3000",
			env:            "development",
			allowedOrigins: nil,
			method:         http.MethodGet,
			origin:         "http://127.0.0.1:3000",
			wantStatus:     http.StatusOK,
			wantAllowOrig:  "http://127.0.0.1:3000",
			wantHandlerRun: true,
		},
		{
			name:           "dev allows https localhost with port",
			env:            "development",
			allowedOrigins: nil,
			method:         http.MethodGet,
			origin:         "https://localhost:5173",
			wantStatus:     http.StatusOK,
			wantAllowOrig:  "https://localhost:5173",
			wantHandlerRun: true,
		},
		{
			name:           "dev normalizes trailing slash on request origin",
			env:            "development",
			allowedOrigins: nil,
			method:         http.MethodGet,
			origin:         "http://localhost:3005/",
			wantStatus:     http.StatusOK,
			wantAllowOrig:  "http://localhost:3005",
			wantHandlerRun: true,
		},
		{
			name:           "dev normalizes whitespace and trailing slashes on configured allowedOrigins",
			env:            "development",
			allowedOrigins: []string{"  https://staging.tyrfintech.com///  ", "", "   "},
			method:         http.MethodGet,
			origin:         "https://staging.tyrfintech.com/",
			wantStatus:     http.StatusOK,
			wantAllowOrig:  "https://staging.tyrfintech.com",
			wantHandlerRun: true,
		},
		{
			name:           "dev rejects non-matching external origin without CORS headers",
			env:            "development",
			allowedOrigins: []string{"https://app.tyrfintech.com"},
			method:         http.MethodGet,
			origin:         "https://evil.example.com",
			wantStatus:     http.StatusOK,
			wantAllowOrig:  "",
			wantHandlerRun: true,
		},
		{
			name:           "dev OPTIONS preflight allowed returns 204",
			env:            "development",
			allowedOrigins: nil,
			method:         http.MethodOptions,
			origin:         "http://localhost:3005",
			wantStatus:     http.StatusNoContent,
			wantAllowOrig:  "http://localhost:3005",
			wantHandlerRun: false,
		},
		{
			name:           "dev OPTIONS preflight forbidden returns 403",
			env:            "development",
			allowedOrigins: []string{"https://app.tyrfintech.com"},
			method:         http.MethodOptions,
			origin:         "https://evil.example.com",
			wantStatus:     http.StatusForbidden,
			wantAllowOrig:  "",
			wantHandlerRun: false,
		},
		{
			name:           "dev missing Origin on GET proceeds without CORS headers",
			env:            "development",
			allowedOrigins: []string{"https://app.tyrfintech.com"},
			method:         http.MethodGet,
			origin:         "",
			wantStatus:     http.StatusOK,
			wantAllowOrig:  "",
			wantHandlerRun: true,
		},
		{
			name:           "dev missing Origin on OPTIONS returns 403",
			env:            "development",
			allowedOrigins: []string{"https://app.tyrfintech.com"},
			method:         http.MethodOptions,
			origin:         "",
			wantStatus:     http.StatusForbidden,
			wantAllowOrig:  "",
			wantHandlerRun: false,
		},

		// Production mode
		{
			name:           "prod allows explicitly listed origin with trailing slash normalization",
			env:            "production",
			allowedOrigins: []string{" https://app.tyrfintech.com/ ", "https://checkout.tyrfintech.com"},
			method:         http.MethodGet,
			origin:         "https://app.tyrfintech.com/",
			wantStatus:     http.StatusOK,
			wantAllowOrig:  "https://app.tyrfintech.com",
			wantHandlerRun: true,
		},
		{
			name:           "prod rejects localhost:3005 on GET (no CORS headers)",
			env:            "production",
			allowedOrigins: []string{"https://app.tyrfintech.com"},
			method:         http.MethodGet,
			origin:         "http://localhost:3005",
			wantStatus:     http.StatusOK,
			wantAllowOrig:  "",
			wantHandlerRun: true,
		},
		{
			name:           "prod rejects 127.0.0.1:3000 on OPTIONS preflight with 403",
			env:            "production",
			allowedOrigins: []string{"https://app.tyrfintech.com"},
			method:         http.MethodOptions,
			origin:         "http://127.0.0.1:3000",
			wantStatus:     http.StatusForbidden,
			wantAllowOrig:  "",
			wantHandlerRun: false,
		},
		{
			name:           "prod allows OPTIONS preflight for allowed origin with 204",
			env:            "production",
			allowedOrigins: []string{"https://app.tyrfintech.com"},
			method:         http.MethodOptions,
			origin:         "https://app.tyrfintech.com",
			wantStatus:     http.StatusNoContent,
			wantAllowOrig:  "https://app.tyrfintech.com",
			wantHandlerRun: false,
		},
		{
			name:           "prod rejects subdomain spoofing origin",
			env:            "production",
			allowedOrigins: []string{"https://app.tyrfintech.com"},
			method:         http.MethodOptions,
			origin:         "https://app.tyrfintech.com.evil.com",
			wantStatus:     http.StatusForbidden,
			wantAllowOrig:  "",
			wantHandlerRun: false,
		},
		{
			name:           "prod rejects missing Origin on OPTIONS with 403",
			env:            "production",
			allowedOrigins: []string{"https://app.tyrfintech.com"},
			method:         http.MethodOptions,
			origin:         "",
			wantStatus:     http.StatusForbidden,
			wantAllowOrig:  "",
			wantHandlerRun: false,
		},
		{
			name:           "prod empty allowedOrigins rejects all origins on OPTIONS",
			env:            "production",
			allowedOrigins: []string{"", "   ", "///"},
			method:         http.MethodOptions,
			origin:         "https://app.tyrfintech.com",
			wantStatus:     http.StatusForbidden,
			wantAllowOrig:  "",
			wantHandlerRun: false,
		},
		{
			name:           "prod rejects http scheme when only https allowed",
			env:            "production",
			allowedOrigins: []string{"https://app.tyrfintech.com"},
			method:         http.MethodOptions,
			origin:         "http://app.tyrfintech.com",
			wantStatus:     http.StatusForbidden,
			wantAllowOrig:  "",
			wantHandlerRun: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handlerRan := false
			r := gin.New()
			r.Use(CORSMiddleware(tc.env, tc.allowedOrigins))
			r.Any("/ping", func(c *gin.Context) {
				handlerRan = true
				c.JSON(http.StatusOK, gin.H{"ok": true})
			})

			req := httptest.NewRequest(tc.method, "/ping", nil)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tc.wantStatus)
			}
			if handlerRan != tc.wantHandlerRun {
				t.Errorf("handlerRan = %v, want %v", handlerRan, tc.wantHandlerRun)
			}

			gotAllowOrig := w.Header().Get("Access-Control-Allow-Origin")
			if gotAllowOrig != tc.wantAllowOrig {
				t.Errorf("Access-Control-Allow-Origin = %q, want %q", gotAllowOrig, tc.wantAllowOrig)
			}

			if tc.wantAllowOrig != "" {
				if got := w.Header().Get("Vary"); !strings.Contains(got, "Origin") {
					t.Errorf("Vary = %q, want it to contain %q", got, "Origin")
				}
				if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
					t.Errorf("Access-Control-Allow-Credentials = %q, want %q", got, "true")
				}
				if got := w.Header().Get("Access-Control-Allow-Headers"); got != expectedHeaders {
					t.Errorf("Access-Control-Allow-Headers = %q, want %q", got, expectedHeaders)
				}
				if got := w.Header().Get("Access-Control-Allow-Methods"); got != expectedMethods {
					t.Errorf("Access-Control-Allow-Methods = %q, want %q", got, expectedMethods)
				}
				if got := w.Header().Get("Access-Control-Max-Age"); got != "86400" {
					t.Errorf("Access-Control-Max-Age = %q, want %q", got, "86400")
				}
			} else {
				if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "" {
					t.Errorf("expected no Access-Control-Allow-Credentials header, got %q", got)
				}
			}
		})
	}
}

func TestCORSMiddleware_ConcurrentStress(t *testing.T) {
	r := gin.New()
	r.Use(CORSMiddleware("production", []string{"https://app.tyrfintech.com/", "https://checkout.tyrfintech.com"}))
	r.GET("/data", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	const workers = 50
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		i := i
		go func() {
			defer wg.Done()
			origin := "https://app.tyrfintech.com"
			wantOrigin := "https://app.tyrfintech.com"
			method := http.MethodGet
			wantStatus := http.StatusOK
			if i%3 == 1 {
				origin = "https://evil.example.com"
				wantOrigin = ""
				method = http.MethodOptions
				wantStatus = http.StatusForbidden
			} else if i%3 == 2 {
				origin = "https://checkout.tyrfintech.com/"
				wantOrigin = "https://checkout.tyrfintech.com"
				method = http.MethodOptions
				wantStatus = http.StatusNoContent
			}

			req := httptest.NewRequest(method, "/data", nil)
			req.Header.Set("Origin", origin)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != wantStatus {
				t.Errorf("goroutine %d: status = %d, want %d", i, w.Code, wantStatus)
			}
			if got := w.Header().Get("Access-Control-Allow-Origin"); got != wantOrigin {
				t.Errorf("goroutine %d: ACAO = %q, want %q", i, got, wantOrigin)
			}
		}()
	}
	wg.Wait()
}

// ---------------------------------------------------------------------------
// 2. AuthRequired
// ---------------------------------------------------------------------------

func TestAuthRequired(t *testing.T) {
	const testSecret = "super-secret-middleware-test-key-32b"
	t.Setenv("JWT_SECRET", testSecret)

	validCookieToken, err := jwtPkg.GenerateToken("user-cookie-123")
	if err != nil {
		t.Fatalf("GenerateToken failed: %v", err)
	}
	validHeaderToken, err := jwtPkg.GenerateToken("user-header-456")
	if err != nil {
		t.Fatalf("GenerateToken failed: %v", err)
	}
	wrongSecretToken := signHS256Token(t, "wrong-secret-key", "user-evil", time.Now().Add(time.Hour), time.Now().Add(-time.Minute))
	expiredToken := signHS256Token(t, testSecret, "user-expired", time.Now().Add(-time.Minute), time.Now().Add(-time.Hour))
	notYetValidToken := signHS256Token(t, testSecret, "user-future", time.Now().Add(time.Hour), time.Now().Add(time.Hour))
	es256Token := signES256Token(t, "user-es256")
	noneAlgToken, err := jwt.NewWithClaims(jwt.SigningMethodNone, jwtPkg.MyCustomClaims{
		UserID: "user-none",
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatalf("failed to sign alg=none token: %v", err)
	}

	tests := []struct {
		name       string
		cookie     *http.Cookie
		authHeader string
		wantStatus int
		wantUserID string
		wantErrMsg string
		wantNext   bool
	}{
		{
			name:       "valid accessToken cookie",
			cookie:     &http.Cookie{Name: "accessToken", Value: validCookieToken},
			wantStatus: http.StatusOK,
			wantUserID: "user-cookie-123",
			wantNext:   true,
		},
		{
			name:       "valid Authorization Bearer header",
			authHeader: "Bearer " + validHeaderToken,
			wantStatus: http.StatusOK,
			wantUserID: "user-header-456",
			wantNext:   true,
		},
		{
			name:       "cookie takes precedence over Authorization header",
			cookie:     &http.Cookie{Name: "accessToken", Value: validCookieToken},
			authHeader: "Bearer " + validHeaderToken,
			wantStatus: http.StatusOK,
			wantUserID: "user-cookie-123",
			wantNext:   true,
		},
		{
			name:       "missing cookie and header returns 401",
			wantStatus: http.StatusUnauthorized,
			wantErrMsg: "authorization token required",
			wantNext:   false,
		},
		{
			name:       "empty Bearer header returns 401",
			authHeader: "Bearer ",
			wantStatus: http.StatusUnauthorized,
			wantErrMsg: "authorization token required",
			wantNext:   false,
		},
		{
			name:       "empty accessToken cookie does not fall back to valid header (current behavior)",
			cookie:     &http.Cookie{Name: "accessToken", Value: ""},
			authHeader: "Bearer " + validHeaderToken,
			wantStatus: http.StatusUnauthorized,
			wantErrMsg: "authorization token required",
			wantNext:   false,
		},
		{
			name:       "malformed token string returns 401",
			authHeader: "Bearer not.a.jwt",
			wantStatus: http.StatusUnauthorized,
			wantErrMsg: "invalid token",
			wantNext:   false,
		},
		{
			name:       "wrong secret token returns 401",
			authHeader: "Bearer " + wrongSecretToken,
			wantStatus: http.StatusUnauthorized,
			wantErrMsg: "invalid token",
			wantNext:   false,
		},
		{
			name:       "expired token returns 401",
			authHeader: "Bearer " + expiredToken,
			wantStatus: http.StatusUnauthorized,
			wantErrMsg: "invalid token",
			wantNext:   false,
		},
		{
			name:       "not-yet-valid token returns 401",
			authHeader: "Bearer " + notYetValidToken,
			wantStatus: http.StatusUnauthorized,
			wantErrMsg: "invalid token",
			wantNext:   false,
		},
		{
			name:       "non-HMAC ES256 token rejected with 401",
			authHeader: "Bearer " + es256Token,
			wantStatus: http.StatusUnauthorized,
			wantErrMsg: "invalid token",
			wantNext:   false,
		},
		{
			name:       "alg=none token rejected with 401",
			authHeader: "Bearer " + noneAlgToken,
			wantStatus: http.StatusUnauthorized,
			wantErrMsg: "invalid token",
			wantNext:   false,
		},
		{
			name:       "invalid cookie overrides valid header and returns 401",
			cookie:     &http.Cookie{Name: "accessToken", Value: "corrupted-cookie"},
			authHeader: "Bearer " + validHeaderToken,
			wantStatus: http.StatusUnauthorized,
			wantErrMsg: "invalid token",
			wantNext:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			nextCalled := false
			var gotUserID any
			var hasUserID bool

			r := gin.New()
			r.GET("/protected", AuthRequired(), func(c *gin.Context) {
				nextCalled = true
				gotUserID, hasUserID = c.Get("userID")
				c.Status(http.StatusOK)
			})

			req := httptest.NewRequest(http.MethodGet, "/protected", nil)
			if tc.cookie != nil {
				req.AddCookie(tc.cookie)
			}
			if tc.authHeader != "" {
				req.Header.Set("Authorization", tc.authHeader)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d (body=%s)", w.Code, tc.wantStatus, w.Body.String())
			}
			if nextCalled != tc.wantNext {
				t.Errorf("nextCalled = %v, want %v", nextCalled, tc.wantNext)
			}
			if tc.wantNext {
				if !hasUserID {
					t.Fatalf("expected userID to be set in gin context")
				}
				if gotUserID != tc.wantUserID {
					t.Errorf("userID = %v, want %q", gotUserID, tc.wantUserID)
				}
			} else {
				if hasUserID {
					t.Errorf("expected userID not to be set on failure, got %v", gotUserID)
				}
				body := decodeJSONBody(t, w)
				if gotErr, _ := body["error"].(string); gotErr != tc.wantErrMsg {
					t.Errorf("error = %q, want %q", gotErr, tc.wantErrMsg)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 3. MerchantAuthRequired & GetAuthenticatedMerchant
// ---------------------------------------------------------------------------

func TestMerchantAuthRequired(t *testing.T) {
	activeMerchant := &models.Merchant{
		ID:                       "merch-001",
		Name:                     "Foodeli Inc",
		Email:                    "billing@foodeli.test",
		SettlementWalletID:       "wallet-settle-001",
		FeePercentageBasisPoints: 200,
		Status:                   models.MerchantStatusActive,
		CreatedAt:                time.Now().UTC(),
	}
	const validRawKey = "tyr_live_secret_key_abc123"

	tests := []struct {
		name           string
		authHeader     string
		repoErr        error
		wantStatus     int
		wantErrMsg     string
		wantNext       bool
		wantMerchantID string
		wantRepoCalls  int64
	}{
		{
			name:          "missing Authorization header returns 401",
			authHeader:    "",
			wantStatus:    http.StatusUnauthorized,
			wantErrMsg:    "Unauthorized: API key required in Authorization header",
			wantNext:      false,
			wantRepoCalls: 0,
		},
		{
			name:          "non-Bearer Basic header returns 401",
			authHeader:    "Basic dXNlcjpwYXNz",
			wantStatus:    http.StatusUnauthorized,
			wantErrMsg:    "Unauthorized: API key required in Authorization header",
			wantNext:      false,
			wantRepoCalls: 0,
		},
		{
			name:          "lowercase bearer prefix rejected with 401",
			authHeader:    "bearer " + validRawKey,
			wantStatus:    http.StatusUnauthorized,
			wantErrMsg:    "Unauthorized: API key required in Authorization header",
			wantNext:      false,
			wantRepoCalls: 0,
		},
		{
			name:          "raw key without Bearer prefix returns 401",
			authHeader:    validRawKey,
			wantStatus:    http.StatusUnauthorized,
			wantErrMsg:    "Unauthorized: API key required in Authorization header",
			wantNext:      false,
			wantRepoCalls: 0,
		},
		{
			name:          "empty key after Bearer returns 401",
			authHeader:    "Bearer ",
			wantStatus:    http.StatusUnauthorized,
			wantErrMsg:    "Unauthorized: Empty API key provided",
			wantNext:      false,
			wantRepoCalls: 0,
		},
		{
			name:           "valid Bearer API key matches SHA-256 hash and populates context",
			authHeader:     "Bearer " + validRawKey,
			wantStatus:     http.StatusOK,
			wantNext:       true,
			wantMerchantID: activeMerchant.ID,
			wantRepoCalls:  1,
		},
		{
			name:          "unknown API key returns 401",
			authHeader:    "Bearer tyr_live_unknown_key",
			wantStatus:    http.StatusUnauthorized,
			wantErrMsg:    "Unauthorized: Invalid or inactive API key",
			wantNext:      false,
			wantRepoCalls: 1,
		},
		{
			name:          "repository error returns 401",
			authHeader:    "Bearer " + validRawKey,
			repoErr:       errors.New("db connection timeout"),
			wantStatus:    http.StatusUnauthorized,
			wantErrMsg:    "Unauthorized: Invalid or inactive API key",
			wantNext:      false,
			wantRepoCalls: 1,
		},
		{
			name:          "whitespace-only key bypasses empty check and hashes spaces to repo lookup",
			authHeader:    "Bearer    ",
			wantStatus:    http.StatusUnauthorized,
			wantErrMsg:    "Unauthorized: Invalid or inactive API key",
			wantNext:      false,
			wantRepoCalls: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := newMockMerchantRepo()
			expectedHash := repo.addMerchant(validRawKey, activeMerchant)
			repo.errOverride = tc.repoErr

			nextCalled := false
			var gotMerchant *models.Merchant
			var gotMerchantOK bool
			var gotMerchantID any
			var hasMerchantID bool

			r := gin.New()
			r.POST("/charges", MerchantAuthRequired(repo), func(c *gin.Context) {
				nextCalled = true
				gotMerchant, gotMerchantOK = GetAuthenticatedMerchant(c)
				gotMerchantID, hasMerchantID = c.Get("merchantID")
				c.Status(http.StatusOK)
			})

			req := httptest.NewRequest(http.MethodPost, "/charges", nil)
			if tc.authHeader != "" {
				req.Header.Set("Authorization", tc.authHeader)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d (body=%s)", w.Code, tc.wantStatus, w.Body.String())
			}
			if nextCalled != tc.wantNext {
				t.Errorf("nextCalled = %v, want %v", nextCalled, tc.wantNext)
			}
			if gotCalls := repo.calls.Load(); gotCalls != tc.wantRepoCalls {
				t.Errorf("repo calls = %d, want %d", gotCalls, tc.wantRepoCalls)
			}

			if tc.wantNext {
				if !gotMerchantOK || gotMerchant == nil {
					t.Fatalf("GetAuthenticatedMerchant returned (%v, %v), want active merchant", gotMerchant, gotMerchantOK)
				}
				if gotMerchant.ID != tc.wantMerchantID {
					t.Errorf("merchant.ID = %q, want %q", gotMerchant.ID, tc.wantMerchantID)
				}
				if !hasMerchantID || gotMerchantID != tc.wantMerchantID {
					t.Errorf("context merchantID = (%v, %v), want %q", gotMerchantID, hasMerchantID, tc.wantMerchantID)
				}
				repo.mu.RLock()
				lastHash := repo.lastKeyHash
				repo.mu.RUnlock()
				if lastHash != expectedHash {
					t.Errorf("hashed API key = %q, want SHA-256 %q", lastHash, expectedHash)
				}
			} else {
				body := decodeJSONBody(t, w)
				if gotErr, _ := body["error"].(string); gotErr != tc.wantErrMsg {
					t.Errorf("error = %q, want %q", gotErr, tc.wantErrMsg)
				}
			}
		})
	}
}

func TestMerchantAuthRequired_ConcurrentStress(t *testing.T) {
	repo := newMockMerchantRepo()
	merchant := &models.Merchant{ID: "merch-stress", Status: models.MerchantStatusActive}
	const validKey = "tyr_live_stress_key"
	repo.addMerchant(validKey, merchant)

	r := gin.New()
	r.POST("/charges", MerchantAuthRequired(repo), func(c *gin.Context) {
		m, ok := GetAuthenticatedMerchant(c)
		if !ok || m.ID != merchant.ID {
			c.Status(http.StatusInternalServerError)
			return
		}
		c.Status(http.StatusOK)
	})

	const workers = 50
	var okCount, unauthCount atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		i := i
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/charges", nil)
			if i%2 == 0 {
				req.Header.Set("Authorization", "Bearer "+validKey)
			} else {
				req.Header.Set("Authorization", fmt.Sprintf("Bearer invalid-%d", i))
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			switch w.Code {
			case http.StatusOK:
				okCount.Add(1)
			case http.StatusUnauthorized:
				unauthCount.Add(1)
			default:
				t.Errorf("goroutine %d: unexpected status %d", i, w.Code)
			}
		}()
	}
	wg.Wait()

	if okCount.Load() != workers/2 || unauthCount.Load() != workers/2 {
		t.Errorf("counts: ok=%d unauth=%d, want %d each", okCount.Load(), unauthCount.Load(), workers/2)
	}
}

func TestGetAuthenticatedMerchant(t *testing.T) {
	validMerchant := &models.Merchant{ID: "merch-xyz", Name: "Acme"}

	tests := []struct {
		name   string
		setup  func(c *gin.Context)
		wantM  *models.Merchant
		wantOK bool
	}{
		{
			name:   "missing key returns nil, false",
			setup:  func(_ *gin.Context) {},
			wantM:  nil,
			wantOK: false,
		},
		{
			name: "wrong type string returns nil, false",
			setup: func(c *gin.Context) {
				c.Set("merchant", "not-a-merchant-pointer")
			},
			wantM:  nil,
			wantOK: false,
		},
		{
			name: "non-pointer models.Merchant value returns nil, false",
			setup: func(c *gin.Context) {
				c.Set("merchant", *validMerchant)
			},
			wantM:  nil,
			wantOK: false,
		},
		{
			name: "untyped nil value returns nil, false",
			setup: func(c *gin.Context) {
				c.Set("merchant", nil)
			},
			wantM:  nil,
			wantOK: false,
		},
		{
			name: "typed nil *models.Merchant returns nil, true",
			setup: func(c *gin.Context) {
				var m *models.Merchant
				c.Set("merchant", m)
			},
			wantM:  nil,
			wantOK: true,
		},
		{
			name: "valid *models.Merchant returns merchant, true",
			setup: func(c *gin.Context) {
				c.Set("merchant", validMerchant)
			},
			wantM:  validMerchant,
			wantOK: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
			tc.setup(c)

			gotM, gotOK := GetAuthenticatedMerchant(c)
			if gotOK != tc.wantOK {
				t.Errorf("ok = %v, want %v", gotOK, tc.wantOK)
			}
			if gotM != tc.wantM {
				t.Errorf("merchant = %v, want %v", gotM, tc.wantM)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 4. RedisRateLimiter.Limit (fail-open paths)
// ---------------------------------------------------------------------------

func TestRedisRateLimiter_Limit_FailOpen(t *testing.T) {
	// Closed ephemeral port guarantees fast connection-refused error without external Redis.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to bind ephemeral port: %v", err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	unreachableClient := redis.NewClient(&redis.Options{
		Addr:        closedAddr,
		DialTimeout: 200 * time.Millisecond,
		ReadTimeout: 200 * time.Millisecond,
		MaxRetries:  -1,
	})
	defer func() { _ = unreachableClient.Close() }()

	tests := []struct {
		name    string
		limiter *RedisRateLimiter
	}{
		{
			name:    "nil receiver fails open without panic",
			limiter: nil,
		},
		{
			name:    "NewRedisRateLimiter(nil) fails open without panic",
			limiter: NewRedisRateLimiter(nil),
		},
		{
			name:    "unreachable redis client fails open without panic",
			limiter: NewRedisRateLimiter(unreachableClient),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			nextCalled := false
			r := gin.New()
			r.Use(tc.limiter.Limit("auth", 1, time.Minute))
			r.POST("/login", func(c *gin.Context) {
				nextCalled = true
				c.Status(http.StatusOK)
			})

			req := httptest.NewRequest(http.MethodPost, "/login", nil)
			req.RemoteAddr = "203.0.113.42:54321"
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Errorf("status = %d, want %d (fail-open)", w.Code, http.StatusOK)
			}
			if !nextCalled {
				t.Errorf("expected downstream handler to run on fail-open")
			}
		})
	}
}

func TestRedisRateLimiter_NilFailOpen_ConcurrentStress(t *testing.T) {
	limiters := []*RedisRateLimiter{nil, NewRedisRateLimiter(nil)}
	for idx, lim := range limiters {
		lim := lim
		t.Run(fmt.Sprintf("limiter_%d", idx), func(t *testing.T) {
			r := gin.New()
			r.Use(lim.Limit("api", 2, time.Minute))
			r.GET("/ping", func(c *gin.Context) {
				c.Status(http.StatusOK)
			})

			const workers = 50
			var wg sync.WaitGroup
			wg.Add(workers)
			for i := 0; i < workers; i++ {
				go func() {
					defer wg.Done()
					req := httptest.NewRequest(http.MethodGet, "/ping", nil)
					req.RemoteAddr = "198.51.100.7:1234"
					w := httptest.NewRecorder()
					r.ServeHTTP(w, req)
					if w.Code != http.StatusOK {
						t.Errorf("status = %d, want %d", w.Code, http.StatusOK)
					}
				}()
			}
			wg.Wait()
		})
	}
}

// ---------------------------------------------------------------------------
// 5. PrometheusMiddleware
// ---------------------------------------------------------------------------

func TestPrometheusMiddleware(t *testing.T) {
	const registeredRoute = "/test/mw-prom/items/:id"
	const requestPath = "/test/mw-prom/items/42"
	const unmatchedPath = "/test/mw-prom/does-not-exist-404"

	r := gin.New()
	r.Use(PrometheusMiddleware())
	r.GET(registeredRoute, func(c *gin.Context) {
		c.JSON(http.StatusCreated, gin.H{"id": c.Param("id")})
	})

	t.Run("registered route records full route pattern label", func(t *testing.T) {
		beforeTotal := testutil.ToFloat64(metrics.HTTPRequestsTotal.WithLabelValues(http.MethodGet, registeredRoute, "201"))
		beforeCount := histogramSampleCount(t, "http_request_duration_seconds", http.MethodGet, registeredRoute)

		req := httptest.NewRequest(http.MethodGet, requestPath, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusCreated)
		}

		afterTotal := testutil.ToFloat64(metrics.HTTPRequestsTotal.WithLabelValues(http.MethodGet, registeredRoute, "201"))
		if diff := afterTotal - beforeTotal; diff != 1 {
			t.Errorf("HTTPRequestsTotal delta = %v, want 1", diff)
		}

		afterCount := histogramSampleCount(t, "http_request_duration_seconds", http.MethodGet, registeredRoute)
		if diff := afterCount - beforeCount; diff != 1 {
			t.Errorf("HTTPReqDuration sample count delta = %d, want 1", diff)
		}
	})

	t.Run("unmatched 404 route records unknown path label without panic", func(t *testing.T) {
		beforeTotal := testutil.ToFloat64(metrics.HTTPRequestsTotal.WithLabelValues(http.MethodGet, "unknown", "404"))
		beforeCount := histogramSampleCount(t, "http_request_duration_seconds", http.MethodGet, "unknown")

		req := httptest.NewRequest(http.MethodGet, unmatchedPath, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusNotFound)
		}

		afterTotal := testutil.ToFloat64(metrics.HTTPRequestsTotal.WithLabelValues(http.MethodGet, "unknown", "404"))
		if diff := afterTotal - beforeTotal; diff != 1 {
			t.Errorf("HTTPRequestsTotal(unknown,404) delta = %v, want 1", diff)
		}

		afterCount := histogramSampleCount(t, "http_request_duration_seconds", http.MethodGet, "unknown")
		if diff := afterCount - beforeCount; diff != 1 {
			t.Errorf("HTTPReqDuration(unknown) sample count delta = %d, want 1", diff)
		}
	})

	t.Run("concurrent requests increment counters accurately", func(t *testing.T) {
		const concRoute = "/test/mw-prom/concurrent"
		cr := gin.New()
		cr.Use(PrometheusMiddleware())
		cr.POST(concRoute, func(c *gin.Context) {
			c.Status(http.StatusOK)
		})

		beforeTotal := testutil.ToFloat64(metrics.HTTPRequestsTotal.WithLabelValues(http.MethodPost, concRoute, "200"))
		beforeCount := histogramSampleCount(t, "http_request_duration_seconds", http.MethodPost, concRoute)

		const workers = 40
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func() {
				defer wg.Done()
				req := httptest.NewRequest(http.MethodPost, concRoute, nil)
				w := httptest.NewRecorder()
				cr.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					t.Errorf("status = %d, want %d", w.Code, http.StatusOK)
				}
			}()
		}
		wg.Wait()

		afterTotal := testutil.ToFloat64(metrics.HTTPRequestsTotal.WithLabelValues(http.MethodPost, concRoute, "200"))
		if diff := afterTotal - beforeTotal; diff != workers {
			t.Errorf("HTTPRequestsTotal delta = %v, want %d", diff, workers)
		}
		afterCount := histogramSampleCount(t, "http_request_duration_seconds", http.MethodPost, concRoute)
		if diff := afterCount - beforeCount; diff != workers {
			t.Errorf("HTTPReqDuration sample count delta = %d, want %d", diff, workers)
		}
	})
}
