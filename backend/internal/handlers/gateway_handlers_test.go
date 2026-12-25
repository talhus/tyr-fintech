package handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/iamtbay/tyr-fintech/internal/dto"
	"github.com/iamtbay/tyr-fintech/internal/handlers"
	"github.com/iamtbay/tyr-fintech/internal/models"
	"github.com/iamtbay/tyr-fintech/internal/services"
)

func init() {
	gin.SetMode(gin.TestMode)
}

// Compile-time assertions guaranteeing mocks match exact service interfaces.
var (
	_ services.ChargeService   = (*mockChargeService)(nil)
	_ services.CheckoutService = (*mockCheckoutService)(nil)
)

type chargeCall struct {
	merchant       *models.Merchant
	idempotencyKey string
	req            dto.ChargeRequest
}

type mockChargeService struct {
	mu            sync.Mutex
	calls         []chargeCall
	processCharge func(ctx context.Context, merchant *models.Merchant, idempotencyKey string, req *dto.ChargeRequest) (*dto.ChargeResponse, int, error)
}

func (m *mockChargeService) ProcessCharge(ctx context.Context, merchant *models.Merchant, idempotencyKey string, req *dto.ChargeRequest) (*dto.ChargeResponse, int, error) {
	m.mu.Lock()
	var copiedReq dto.ChargeRequest
	if req != nil {
		copiedReq = *req
	}
	m.calls = append(m.calls, chargeCall{
		merchant:       merchant,
		idempotencyKey: idempotencyKey,
		req:            copiedReq,
	})
	fn := m.processCharge
	m.mu.Unlock()

	if fn != nil {
		return fn(ctx, merchant, idempotencyKey, req)
	}
	return &dto.ChargeResponse{
		Success:       true,
		TransactionID: "trx_default123",
		Status:        "SUCCEEDED",
		FailureReason: "",
	}, http.StatusOK, nil
}

func (m *mockChargeService) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

func (m *mockChargeService) snapshotCalls() []chargeCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]chargeCall, len(m.calls))
	copy(out, m.calls)
	return out
}

type mockCheckoutService struct {
	mu sync.Mutex

	createCalled bool
	createMerch  *models.Merchant
	createReq    dto.CreateCheckoutSessionRequest
	createFn     func(ctx context.Context, merchant *models.Merchant, req *dto.CreateCheckoutSessionRequest) (*dto.CreateCheckoutSessionResponse, error)

	getCalled    bool
	getSessionID string
	getFn        func(ctx context.Context, sessionID string) (*dto.CheckoutSessionDetailsResponse, error)

	payCalled    bool
	paySessionID string
	payUserID    string
	payReq       dto.PayCheckoutSessionRequest
	payFn        func(ctx context.Context, sessionID, userID string, req *dto.PayCheckoutSessionRequest) (*dto.PayCheckoutSessionResponse, error)
}

func (m *mockCheckoutService) CreateSession(ctx context.Context, merchant *models.Merchant, req *dto.CreateCheckoutSessionRequest) (*dto.CreateCheckoutSessionResponse, error) {
	m.mu.Lock()
	m.createCalled = true
	m.createMerch = merchant
	if req != nil {
		m.createReq = *req
	}
	fn := m.createFn
	m.mu.Unlock()

	if fn != nil {
		return fn(ctx, merchant, req)
	}
	return &dto.CreateCheckoutSessionResponse{
		SessionID:   "cs_live_default1234",
		CheckoutURL: "http://localhost:3005/checkout?session_id=cs_live_default1234",
		Status:      string(models.CheckoutStatusPending),
		ExpiresAt:   time.Date(2026, 12, 25, 12, 30, 0, 0, time.UTC),
	}, nil
}

func (m *mockCheckoutService) GetSessionDetails(ctx context.Context, sessionID string) (*dto.CheckoutSessionDetailsResponse, error) {
	m.mu.Lock()
	m.getCalled = true
	m.getSessionID = sessionID
	fn := m.getFn
	m.mu.Unlock()

	if fn != nil {
		return fn(ctx, sessionID)
	}
	return &dto.CheckoutSessionDetailsResponse{
		SessionID:    sessionID,
		MerchantName: "Foodeli Inc.",
		OrderID:      "ord_1001",
		Amount:       15000,
		Currency:     "TRY",
		Status:       string(models.CheckoutStatusPending),
		ExpiresAt:    time.Date(2026, 12, 25, 12, 30, 0, 0, time.UTC),
	}, nil
}

func (m *mockCheckoutService) PaySession(ctx context.Context, sessionID, userID string, req *dto.PayCheckoutSessionRequest) (*dto.PayCheckoutSessionResponse, error) {
	m.mu.Lock()
	m.payCalled = true
	m.paySessionID = sessionID
	m.payUserID = userID
	if req != nil {
		m.payReq = *req
	}
	fn := m.payFn
	m.mu.Unlock()

	if fn != nil {
		return fn(ctx, sessionID, userID, req)
	}
	return &dto.PayCheckoutSessionResponse{
		Success:       true,
		TransactionID: "trx_checkout_001",
		Status:        "SUCCEEDED",
		RedirectURL:   "https://foodeli.example/callback?status=SUCCEEDED&transaction_id=trx_checkout_001",
	}, nil
}

func newTestMerchant() *models.Merchant {
	return &models.Merchant{
		ID:                       "mrc_01950a00-0000-7000-8000-000000000001",
		Name:                     "Foodeli Inc.",
		Email:                    "billing@foodeli.example",
		SettlementWalletID:       "550e8400-e29b-41d4-a716-446655440099",
		FeePercentageBasisPoints: 200,
		Status:                   models.MerchantStatusActive,
		CreatedAt:                time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
}

func newChargeRouter(h *handlers.ChargeHandler, setMerchant func(*gin.Context)) *gin.Engine {
	r := gin.New()
	if setMerchant != nil {
		r.Use(func(c *gin.Context) {
			setMerchant(c)
			c.Next()
		})
	}
	r.POST("/api/v1/charges", h.ProcessCharge)
	return r
}

func newCheckoutRouter(h *handlers.CheckoutHandler, setAuth func(*gin.Context)) *gin.Engine {
	r := gin.New()
	if setAuth != nil {
		r.Use(func(c *gin.Context) {
			setAuth(c)
			c.Next()
		})
	}
	r.POST("/api/v1/checkout/sessions", h.CreateSession)
	r.GET("/api/v1/checkout/sessions/:session_id", h.GetSessionDetails)
	r.POST("/api/v1/checkout/sessions/:session_id/pay", h.PaySession)
	return r
}

func validChargePayloadJSON() string {
	return `{
		"amount": 10000,
		"currency": "TRY",
		"card_number": "4111111111111111",
		"card_holder_name": "Ada Lovelace",
		"expire_month": "12",
		"expire_year": "2030",
		"cvv": "123"
	}`
}

func validCreateSessionPayloadJSON() string {
	return `{
		"order_id": "ord_98765",
		"amount": 25050,
		"currency": "TRY",
		"callback_url": "https://foodeli.example/payment/return",
		"webhook_url": "https://foodeli.example/webhooks/tyr"
	}`
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("failed to marshal test payload: %v", err)
	}
	return b
}

// --- 1. ChargeHandler.ProcessCharge Tests ---

func TestChargeHandler_ProcessCharge_AuthContext(t *testing.T) {
	tests := []struct {
		name        string
		setMerchant func(*gin.Context)
	}{
		{
			name:        "missing merchant key in context",
			setMerchant: nil,
		},
		{
			name: "typed nil merchant pointer in context",
			setMerchant: func(c *gin.Context) {
				var m *models.Merchant
				c.Set("merchant", m)
			},
		},
		{
			name: "untyped nil merchant in context",
			setMerchant: func(c *gin.Context) {
				c.Set("merchant", nil)
			},
		},
		{
			name: "wrong type stored under merchant key",
			setMerchant: func(c *gin.Context) {
				c.Set("merchant", "not-a-merchant-struct")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &mockChargeService{}
			h := handlers.NewChargeHandler(svc)
			router := newChargeRouter(h, tc.setMerchant)

			req := httptest.NewRequest(http.MethodPost, "/api/v1/charges", bytes.NewBufferString(validChargePayloadJSON()))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			if w.Code != http.StatusUnauthorized {
				t.Fatalf("expected status %d, got %d (body: %s)", http.StatusUnauthorized, w.Code, w.Body.String())
			}
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("expected valid JSON error body, got %q: %v", w.Body.String(), err)
			}
			if msg, _ := body["error"].(string); msg == "" {
				t.Fatalf("expected non-empty error message, got %v", body)
			}
			if svc.callCount() != 0 {
				t.Fatalf("expected chargeService not to be called, got %d calls", svc.callCount())
			}
		})
	}
}

func TestChargeHandler_ProcessCharge_ValidationErrors(t *testing.T) {
	merchant := newTestMerchant()
	tests := []struct {
		name string
		body string
	}{
		{name: "empty body", body: ""},
		{name: "malformed JSON", body: `{"amount": 1000, "currency":`},
		{name: "empty JSON object", body: `{}`},
		{
			name: "zero amount",
			body: `{"amount":0,"currency":"TRY","card_number":"4111111111111111","card_holder_name":"Ada","expire_month":"12","expire_year":"2030","cvv":"123"}`,
		},
		{
			name: "negative amount",
			body: `{"amount":-500,"currency":"TRY","card_number":"4111111111111111","card_holder_name":"Ada","expire_month":"12","expire_year":"2030","cvv":"123"}`,
		},
		{
			name: "currency too short",
			body: `{"amount":100,"currency":"TR","card_number":"4111111111111111","card_holder_name":"Ada","expire_month":"12","expire_year":"2030","cvv":"123"}`,
		},
		{
			name: "currency too long",
			body: `{"amount":100,"currency":"TRYX","card_number":"4111111111111111","card_holder_name":"Ada","expire_month":"12","expire_year":"2030","cvv":"123"}`,
		},
		{
			name: "card_number too short (11 chars)",
			body: `{"amount":100,"currency":"TRY","card_number":"41111111111","card_holder_name":"Ada","expire_month":"12","expire_year":"2030","cvv":"123"}`,
		},
		{
			name: "card_number too long (20 chars)",
			body: `{"amount":100,"currency":"TRY","card_number":"41111111111111111111","card_holder_name":"Ada","expire_month":"12","expire_year":"2030","cvv":"123"}`,
		},
		{
			name: "missing card_holder_name",
			body: `{"amount":100,"currency":"TRY","card_number":"4111111111111111","expire_month":"12","expire_year":"2030","cvv":"123"}`,
		},
		{
			name: "missing expire_month",
			body: `{"amount":100,"currency":"TRY","card_number":"4111111111111111","card_holder_name":"Ada","expire_year":"2030","cvv":"123"}`,
		},
		{
			name: "missing expire_year",
			body: `{"amount":100,"currency":"TRY","card_number":"4111111111111111","card_holder_name":"Ada","expire_month":"12","cvv":"123"}`,
		},
		{
			name: "cvv too short (2 chars)",
			body: `{"amount":100,"currency":"TRY","card_number":"4111111111111111","card_holder_name":"Ada","expire_month":"12","expire_year":"2030","cvv":"12"}`,
		},
		{
			name: "cvv too long (5 chars)",
			body: `{"amount":100,"currency":"TRY","card_number":"4111111111111111","card_holder_name":"Ada","expire_month":"12","expire_year":"2030","cvv":"12345"}`,
		},
		{
			name: "wrong type for amount",
			body: `{"amount":"1000","currency":"TRY","card_number":"4111111111111111","card_holder_name":"Ada","expire_month":"12","expire_year":"2030","cvv":"123"}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &mockChargeService{}
			h := handlers.NewChargeHandler(svc)
			router := newChargeRouter(h, func(c *gin.Context) {
				c.Set("merchant", merchant)
			})

			req := httptest.NewRequest(http.MethodPost, "/api/v1/charges", bytes.NewBufferString(tc.body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected status %d, got %d (body: %s)", http.StatusBadRequest, w.Code, w.Body.String())
			}

			var resp dto.ChargeResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("failed to unmarshal ChargeResponse: %v (body: %s)", err, w.Body.String())
			}
			if resp.Success {
				t.Errorf("expected success=false, got true")
			}
			if resp.TransactionID != "" {
				t.Errorf("expected empty transaction_id, got %q", resp.TransactionID)
			}
			if resp.Status != "FAILED" {
				t.Errorf("expected status=FAILED, got %q", resp.Status)
			}
			if !strings.HasPrefix(resp.FailureReason, "Invalid request payload: ") {
				t.Errorf("expected failure_reason starting with 'Invalid request payload: ', got %q", resp.FailureReason)
			}
			if svc.callCount() != 0 {
				t.Errorf("expected chargeService not to be called, got %d calls", svc.callCount())
			}
		})
	}
}

func TestChargeHandler_ProcessCharge_Success(t *testing.T) {
	merchant := newTestMerchant()
	tests := []struct {
		name           string
		idempotencyKey string
		payload        dto.ChargeRequest
	}{
		{
			name:           "standard charge with idempotency key",
			idempotencyKey: "idem-key-abc-123",
			payload: dto.ChargeRequest{
				Amount:         10000,
				Currency:       "TRY",
				CardNumber:     "4111111111111111",
				CardHolderName: "Ada Lovelace",
				ExpireMonth:    "12",
				ExpireYear:     "2030",
				CVV:            "123",
			},
		},
		{
			name:           "boundary minimum field values without idempotency key",
			idempotencyKey: "",
			payload: dto.ChargeRequest{
				Amount:         1,
				Currency:       "USD",
				CardNumber:     "411111111111", // 12 chars
				CardHolderName: "A",
				ExpireMonth:    "01",
				ExpireYear:     "2029",
				CVV:            "123", // 3 chars
			},
		},
		{
			name:           "boundary maximum card_number and cvv lengths",
			idempotencyKey: "idem-key-max-bounds",
			payload: dto.ChargeRequest{
				Amount:         999999999,
				Currency:       "EUR",
				CardNumber:     "4111 1111 1111 1111", // 19 chars
				CardHolderName: "Grace Hopper",
				ExpireMonth:    "12",
				ExpireYear:     "2035",
				CVV:            "1234", // 4 chars
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			expectedResp := &dto.ChargeResponse{
				Success:       true,
				TransactionID: "trx_0123456789",
				Status:        "SUCCEEDED",
				FailureReason: "",
			}
			svc := &mockChargeService{
				processCharge: func(ctx context.Context, m *models.Merchant, key string, req *dto.ChargeRequest) (*dto.ChargeResponse, int, error) {
					if ctx == nil {
						t.Error("expected non-nil context")
					}
					return expectedResp, http.StatusOK, nil
				},
			}
			h := handlers.NewChargeHandler(svc)
			router := newChargeRouter(h, func(c *gin.Context) {
				c.Set("merchant", merchant)
			})

			req := httptest.NewRequest(http.MethodPost, "/api/v1/charges", bytes.NewReader(mustMarshal(t, tc.payload)))
			req.Header.Set("Content-Type", "application/json")
			if tc.idempotencyKey != "" {
				req.Header.Set("Idempotency-Key", tc.idempotencyKey)
			}
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("expected status %d, got %d (body: %s)", http.StatusOK, w.Code, w.Body.String())
			}

			var resp dto.ChargeResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("failed to unmarshal response: %v", err)
			}
			if resp != *expectedResp {
				t.Fatalf("expected response %+v, got %+v", *expectedResp, resp)
			}

			calls := svc.snapshotCalls()
			if len(calls) != 1 {
				t.Fatalf("expected 1 service call, got %d", len(calls))
			}
			if calls[0].merchant != merchant {
				t.Errorf("expected merchant pointer %p, got %p", merchant, calls[0].merchant)
			}
			if calls[0].idempotencyKey != tc.idempotencyKey {
				t.Errorf("expected idempotency key %q, got %q", tc.idempotencyKey, calls[0].idempotencyKey)
			}
			if calls[0].req != tc.payload {
				t.Errorf("expected parsed request %+v, got %+v", tc.payload, calls[0].req)
			}
		})
	}
}

func TestChargeHandler_ProcessCharge_DeclineStatusPassthrough(t *testing.T) {
	merchant := newTestMerchant()
	tests := []struct {
		name           string
		serviceStatus  int
		failureReason  string
		idempotencyKey string
	}{
		{
			name:           "402 Payment Required insufficient funds",
			serviceStatus:  http.StatusPaymentRequired,
			failureReason:  "Insufficient funds",
			idempotencyKey: "idem-decline-402",
		},
		{
			name:           "400 Bad Request invalid card",
			serviceStatus:  http.StatusBadRequest,
			failureReason:  "Invalid card number",
			idempotencyKey: "idem-decline-400",
		},
		{
			name:           "400 Bad Request expired card",
			serviceStatus:  http.StatusBadRequest,
			failureReason:  "Card expired",
			idempotencyKey: "idem-decline-expired",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svcResp := &dto.ChargeResponse{
				Success:       false,
				TransactionID: "",
				Status:        "FAILED",
				FailureReason: tc.failureReason,
			}
			svc := &mockChargeService{
				processCharge: func(ctx context.Context, m *models.Merchant, key string, req *dto.ChargeRequest) (*dto.ChargeResponse, int, error) {
					return svcResp, tc.serviceStatus, nil
				},
			}
			h := handlers.NewChargeHandler(svc)
			router := newChargeRouter(h, func(c *gin.Context) {
				c.Set("merchant", merchant)
			})

			req := httptest.NewRequest(http.MethodPost, "/api/v1/charges", bytes.NewBufferString(validChargePayloadJSON()))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", tc.idempotencyKey)
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			if w.Code != tc.serviceStatus {
				t.Fatalf("expected status %d, got %d (body: %s)", tc.serviceStatus, w.Code, w.Body.String())
			}

			var resp dto.ChargeResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("failed to unmarshal response: %v", err)
			}
			if resp != *svcResp {
				t.Fatalf("expected response %+v, got %+v", *svcResp, resp)
			}
		})
	}
}

func TestChargeHandler_ProcessCharge_ServiceError(t *testing.T) {
	merchant := newTestMerchant()
	tests := []struct {
		name          string
		serviceStatus int
		serviceErr    error
	}{
		{
			name:          "service returns 500 and error",
			serviceStatus: http.StatusInternalServerError,
			serviceErr:    errors.New("ledger settlement failed: connection refused"),
		},
		{
			name:          "service returns 200 alongside non-nil error",
			serviceStatus: http.StatusOK,
			serviceErr:    errors.New("unexpected internal panic recovered"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &mockChargeService{
				processCharge: func(ctx context.Context, m *models.Merchant, key string, req *dto.ChargeRequest) (*dto.ChargeResponse, int, error) {
					return nil, tc.serviceStatus, tc.serviceErr
				},
			}
			h := handlers.NewChargeHandler(svc)
			router := newChargeRouter(h, func(c *gin.Context) {
				c.Set("merchant", merchant)
			})

			req := httptest.NewRequest(http.MethodPost, "/api/v1/charges", bytes.NewBufferString(validChargePayloadJSON()))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			if w.Code != http.StatusInternalServerError {
				t.Fatalf("expected status %d, got %d (body: %s)", http.StatusInternalServerError, w.Code, w.Body.String())
			}

			var resp dto.ChargeResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("failed to unmarshal response: %v", err)
			}
			expected := dto.ChargeResponse{
				Success:       false,
				TransactionID: "",
				Status:        "FAILED",
				FailureReason: "Internal gateway processing error",
			}
			if resp != expected {
				t.Fatalf("expected response %+v, got %+v", expected, resp)
			}
			if strings.Contains(w.Body.String(), tc.serviceErr.Error()) {
				t.Errorf("response leaked internal error message %q", tc.serviceErr.Error())
			}
		})
	}
}

// --- 2. CheckoutHandler.CreateSession Tests ---

func TestCheckoutHandler_CreateSession_AuthContext(t *testing.T) {
	tests := []struct {
		name    string
		setAuth func(*gin.Context)
	}{
		{name: "missing merchant", setAuth: nil},
		{
			name: "typed nil merchant",
			setAuth: func(c *gin.Context) {
				var m *models.Merchant
				c.Set("merchant", m)
			},
		},
		{
			name: "wrong type merchant",
			setAuth: func(c *gin.Context) {
				c.Set("merchant", 42)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &mockCheckoutService{}
			h := handlers.NewCheckoutHandler(svc)
			router := newCheckoutRouter(h, tc.setAuth)

			req := httptest.NewRequest(http.MethodPost, "/api/v1/checkout/sessions", bytes.NewBufferString(validCreateSessionPayloadJSON()))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			if w.Code != http.StatusUnauthorized {
				t.Fatalf("expected status %d, got %d (body: %s)", http.StatusUnauthorized, w.Code, w.Body.String())
			}
			if svc.createCalled {
				t.Fatalf("expected CreateSession not to be called")
			}
		})
	}
}

func TestCheckoutHandler_CreateSession_ValidationErrors(t *testing.T) {
	merchant := newTestMerchant()
	tests := []struct {
		name string
		body string
	}{
		{name: "empty body", body: ""},
		{name: "malformed JSON", body: `{"order_id":`},
		{name: "empty JSON object", body: `{}`},
		{
			name: "missing order_id",
			body: `{"amount":1000,"currency":"TRY","callback_url":"https://foodeli.example/cb","webhook_url":"https://foodeli.example/wh"}`,
		},
		{
			name: "zero amount",
			body: `{"order_id":"ord_1","amount":0,"currency":"TRY","callback_url":"https://foodeli.example/cb","webhook_url":"https://foodeli.example/wh"}`,
		},
		{
			name: "negative amount",
			body: `{"order_id":"ord_1","amount":-100,"currency":"TRY","callback_url":"https://foodeli.example/cb","webhook_url":"https://foodeli.example/wh"}`,
		},
		{
			name: "invalid currency length",
			body: `{"order_id":"ord_1","amount":1000,"currency":"TR","callback_url":"https://foodeli.example/cb","webhook_url":"https://foodeli.example/wh"}`,
		},
		{
			name: "missing callback_url",
			body: `{"order_id":"ord_1","amount":1000,"currency":"TRY","webhook_url":"https://foodeli.example/wh"}`,
		},
		{
			name: "invalid callback_url",
			body: `{"order_id":"ord_1","amount":1000,"currency":"TRY","callback_url":"not-a-valid-url","webhook_url":"https://foodeli.example/wh"}`,
		},
		{
			name: "missing webhook_url",
			body: `{"order_id":"ord_1","amount":1000,"currency":"TRY","callback_url":"https://foodeli.example/cb"}`,
		},
		{
			name: "invalid webhook_url",
			body: `{"order_id":"ord_1","amount":1000,"currency":"TRY","callback_url":"https://foodeli.example/cb","webhook_url":"invalid-url"}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &mockCheckoutService{}
			h := handlers.NewCheckoutHandler(svc)
			router := newCheckoutRouter(h, func(c *gin.Context) {
				c.Set("merchant", merchant)
			})

			req := httptest.NewRequest(http.MethodPost, "/api/v1/checkout/sessions", bytes.NewBufferString(tc.body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected status %d, got %d (body: %s)", http.StatusBadRequest, w.Code, w.Body.String())
			}
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("failed to unmarshal error body: %v", err)
			}
			if msg, _ := body["error"].(string); !strings.HasPrefix(msg, "Invalid request payload: ") {
				t.Errorf("expected error starting with 'Invalid request payload: ', got %q", msg)
			}
			if svc.createCalled {
				t.Errorf("expected CreateSession not to be called")
			}
		})
	}
}

func TestCheckoutHandler_CreateSession_ServiceError(t *testing.T) {
	merchant := newTestMerchant()
	svc := &mockCheckoutService{
		createFn: func(ctx context.Context, m *models.Merchant, req *dto.CreateCheckoutSessionRequest) (*dto.CreateCheckoutSessionResponse, error) {
			return nil, errors.New("db insert timeout")
		},
	}
	h := handlers.NewCheckoutHandler(svc)
	router := newCheckoutRouter(h, func(c *gin.Context) {
		c.Set("merchant", merchant)
	})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/checkout/sessions", bytes.NewBufferString(validCreateSessionPayloadJSON()))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected status %d, got %d (body: %s)", http.StatusInternalServerError, w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("failed to unmarshal error body: %v", err)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "Failed to create checkout session") {
		t.Errorf("expected error mentioning 'Failed to create checkout session', got %q", msg)
	}
}

func TestCheckoutHandler_CreateSession_Success(t *testing.T) {
	merchant := newTestMerchant()
	expiresAt := time.Date(2026, 12, 25, 13, 0, 0, 0, time.UTC)
	expectedResp := &dto.CreateCheckoutSessionResponse{
		SessionID:   "cs_live_abcdef0123456789",
		CheckoutURL: "https://pay.tyr.example/checkout?session_id=cs_live_abcdef0123456789",
		Status:      string(models.CheckoutStatusPending),
		ExpiresAt:   expiresAt,
	}
	payload := dto.CreateCheckoutSessionRequest{
		OrderID:     "ord_98765",
		Amount:      25050,
		Currency:    "TRY",
		CallbackURL: "https://foodeli.example/payment/return",
		WebhookURL:  "https://foodeli.example/webhooks/tyr",
	}

	svc := &mockCheckoutService{
		createFn: func(ctx context.Context, m *models.Merchant, req *dto.CreateCheckoutSessionRequest) (*dto.CreateCheckoutSessionResponse, error) {
			return expectedResp, nil
		},
	}
	h := handlers.NewCheckoutHandler(svc)
	router := newCheckoutRouter(h, func(c *gin.Context) {
		c.Set("merchant", merchant)
	})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/checkout/sessions", bytes.NewReader(mustMarshal(t, payload)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected status %d, got %d (body: %s)", http.StatusCreated, w.Code, w.Body.String())
	}

	var resp dto.CreateCheckoutSessionResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if resp.SessionID != expectedResp.SessionID {
		t.Errorf("expected session_id %q, got %q", expectedResp.SessionID, resp.SessionID)
	}
	if resp.CheckoutURL != expectedResp.CheckoutURL {
		t.Errorf("expected checkout_url %q, got %q", expectedResp.CheckoutURL, resp.CheckoutURL)
	}
	if resp.Status != expectedResp.Status {
		t.Errorf("expected status %q, got %q", expectedResp.Status, resp.Status)
	}
	if !resp.ExpiresAt.Equal(expectedResp.ExpiresAt) {
		t.Errorf("expected expires_at %v, got %v", expectedResp.ExpiresAt, resp.ExpiresAt)
	}
	if !svc.createCalled {
		t.Fatalf("expected CreateSession to be called")
	}
	if svc.createMerch != merchant {
		t.Errorf("expected merchant pointer %p, got %p", merchant, svc.createMerch)
	}
	if svc.createReq != payload {
		t.Errorf("expected request %+v, got %+v", payload, svc.createReq)
	}
}

// --- 3. CheckoutHandler.GetSessionDetails Tests ---

func TestCheckoutHandler_GetSessionDetails(t *testing.T) {
	expiresAt := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)

	t.Run("found returns 200 OK with expected JSON", func(t *testing.T) {
		expected := &dto.CheckoutSessionDetailsResponse{
			SessionID:    "cs_live_found001",
			MerchantName: "Foodeli Inc.",
			OrderID:      "ord_42",
			Amount:       19900,
			Currency:     "TRY",
			Status:       string(models.CheckoutStatusPending),
			ExpiresAt:    expiresAt,
		}
		svc := &mockCheckoutService{
			getFn: func(ctx context.Context, sessionID string) (*dto.CheckoutSessionDetailsResponse, error) {
				return expected, nil
			},
		}
		h := handlers.NewCheckoutHandler(svc)
		router := newCheckoutRouter(h, nil)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/checkout/sessions/cs_live_found001", nil)
		w := httptest.NewRecorder()

		router.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected status %d, got %d (body: %s)", http.StatusOK, w.Code, w.Body.String())
		}
		var resp dto.CheckoutSessionDetailsResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		if resp.SessionID != expected.SessionID ||
			resp.MerchantName != expected.MerchantName ||
			resp.OrderID != expected.OrderID ||
			resp.Amount != expected.Amount ||
			resp.Currency != expected.Currency ||
			resp.Status != expected.Status ||
			!resp.ExpiresAt.Equal(expected.ExpiresAt) {
			t.Fatalf("expected %+v, got %+v", *expected, resp)
		}
		if !svc.getCalled || svc.getSessionID != "cs_live_found001" {
			t.Errorf("expected GetSessionDetails called with cs_live_found001, got called=%v id=%q", svc.getCalled, svc.getSessionID)
		}
	})

	t.Run("not found returns 404 Not Found", func(t *testing.T) {
		svc := &mockCheckoutService{
			getFn: func(ctx context.Context, sessionID string) (*dto.CheckoutSessionDetailsResponse, error) {
				return nil, errors.New("checkout session not found")
			},
		}
		h := handlers.NewCheckoutHandler(svc)
		router := newCheckoutRouter(h, nil)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/checkout/sessions/cs_live_missing", nil)
		w := httptest.NewRecorder()

		router.ServeHTTP(w, req)

		if w.Code != http.StatusNotFound {
			t.Fatalf("expected status %d, got %d (body: %s)", http.StatusNotFound, w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("failed to unmarshal error body: %v", err)
		}
		if msg, _ := body["error"].(string); msg != "checkout session not found" {
			t.Errorf("expected error 'checkout session not found', got %q", msg)
		}
	})

	t.Run("arbitrary service error also maps to 404 Not Found", func(t *testing.T) {
		svc := &mockCheckoutService{
			getFn: func(ctx context.Context, sessionID string) (*dto.CheckoutSessionDetailsResponse, error) {
				return nil, errors.New("postgres unavailable")
			},
		}
		h := handlers.NewCheckoutHandler(svc)
		router := newCheckoutRouter(h, nil)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/checkout/sessions/cs_live_err", nil)
		w := httptest.NewRecorder()

		router.ServeHTTP(w, req)

		if w.Code != http.StatusNotFound {
			t.Fatalf("expected status %d, got %d (body: %s)", http.StatusNotFound, w.Code, w.Body.String())
		}
	})

	t.Run("empty session_id path param returns 400 Bad Request", func(t *testing.T) {
		svc := &mockCheckoutService{}
		h := handlers.NewCheckoutHandler(svc)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/checkout/sessions/", nil)

		h.GetSessionDetails(c)

		if w.Code != http.StatusBadRequest {
			t.Fatalf("expected status %d, got %d (body: %s)", http.StatusBadRequest, w.Code, w.Body.String())
		}
		if svc.getCalled {
			t.Errorf("expected GetSessionDetails not to be called when session_id is empty")
		}
	})
}

// --- 4. CheckoutHandler.PaySession Tests ---

func TestCheckoutHandler_PaySession_AuthContext(t *testing.T) {
	tests := []struct {
		name    string
		setAuth func(*gin.Context)
	}{
		{name: "missing userID", setAuth: nil},
		{
			name: "empty string userID",
			setAuth: func(c *gin.Context) {
				c.Set("userID", "")
			},
		},
		{
			name: "non-string userID",
			setAuth: func(c *gin.Context) {
				c.Set("userID", 12345)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &mockCheckoutService{}
			h := handlers.NewCheckoutHandler(svc)
			router := newCheckoutRouter(h, tc.setAuth)

			req := httptest.NewRequest(http.MethodPost, "/api/v1/checkout/sessions/cs_live_123/pay", bytes.NewBufferString(`{"wallet_id":"550e8400-e29b-41d4-a716-446655440000"}`))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			if w.Code != http.StatusUnauthorized {
				t.Fatalf("expected status %d, got %d (body: %s)", http.StatusUnauthorized, w.Code, w.Body.String())
			}
			if svc.payCalled {
				t.Errorf("expected PaySession not to be called")
			}
		})
	}
}

func TestCheckoutHandler_PaySession_EmptySessionID(t *testing.T) {
	svc := &mockCheckoutService{}
	h := handlers.NewCheckoutHandler(svc)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("userID", "usr_001")
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/checkout/sessions//pay", bytes.NewBufferString(`{"wallet_id":"550e8400-e29b-41d4-a716-446655440000"}`))
	c.Request.Header.Set("Content-Type", "application/json")

	h.PaySession(c)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected status %d, got %d (body: %s)", http.StatusBadRequest, w.Code, w.Body.String())
	}
	if svc.payCalled {
		t.Errorf("expected PaySession not to be called when session_id is empty")
	}
}

func TestCheckoutHandler_PaySession_ValidationErrors(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "empty body", body: ""},
		{name: "malformed JSON", body: `{"wallet_id":`},
		{name: "missing wallet_id", body: `{}`},
		{name: "empty wallet_id", body: `{"wallet_id":""}`},
		{name: "non-UUID wallet_id", body: `{"wallet_id":"not-a-uuid"}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &mockCheckoutService{}
			h := handlers.NewCheckoutHandler(svc)
			router := newCheckoutRouter(h, func(c *gin.Context) {
				c.Set("userID", "usr_001")
			})

			req := httptest.NewRequest(http.MethodPost, "/api/v1/checkout/sessions/cs_live_123/pay", bytes.NewBufferString(tc.body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected status %d, got %d (body: %s)", http.StatusBadRequest, w.Code, w.Body.String())
			}
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("failed to unmarshal error body: %v", err)
			}
			if msg, _ := body["error"].(string); !strings.HasPrefix(msg, "Invalid request payload: ") {
				t.Errorf("expected error starting with 'Invalid request payload: ', got %q", msg)
			}
			if svc.payCalled {
				t.Errorf("expected PaySession not to be called")
			}
		})
	}
}

func TestCheckoutHandler_PaySession_ServiceError(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{
			name: "insufficient wallet balance",
			err:  errors.New("insufficient wallet balance"),
		},
		{
			name: "session already paid",
			err:  errors.New("checkout session has already been paid"),
		},
		{
			name: "session expired",
			err:  errors.New("checkout session expired"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &mockCheckoutService{
				payFn: func(ctx context.Context, sessionID, userID string, req *dto.PayCheckoutSessionRequest) (*dto.PayCheckoutSessionResponse, error) {
					return nil, tc.err
				},
			}
			h := handlers.NewCheckoutHandler(svc)
			router := newCheckoutRouter(h, func(c *gin.Context) {
				c.Set("userID", "usr_001")
			})

			req := httptest.NewRequest(http.MethodPost, "/api/v1/checkout/sessions/cs_live_123/pay", bytes.NewBufferString(`{"wallet_id":"550e8400-e29b-41d4-a716-446655440000"}`))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected status %d, got %d (body: %s)", http.StatusBadRequest, w.Code, w.Body.String())
			}
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("failed to unmarshal error body: %v", err)
			}
			if msg, _ := body["error"].(string); msg != tc.err.Error() {
				t.Errorf("expected error %q, got %q", tc.err.Error(), msg)
			}
		})
	}
}

func TestCheckoutHandler_PaySession_Success(t *testing.T) {
	const (
		sessionID = "cs_live_pay_success_01"
		userID    = "usr_998877"
		walletID  = "550e8400-e29b-41d4-a716-446655440000"
	)
	expectedResp := &dto.PayCheckoutSessionResponse{
		Success:       true,
		TransactionID: "trx_pay_012345",
		Status:        "SUCCEEDED",
		RedirectURL:   "https://foodeli.example/payment/return?status=SUCCEEDED&transaction_id=trx_pay_012345&order_id=ord_98765&session_id=cs_live_pay_success_01",
	}

	svc := &mockCheckoutService{
		payFn: func(ctx context.Context, sid, uid string, req *dto.PayCheckoutSessionRequest) (*dto.PayCheckoutSessionResponse, error) {
			return expectedResp, nil
		},
	}
	h := handlers.NewCheckoutHandler(svc)
	router := newCheckoutRouter(h, func(c *gin.Context) {
		c.Set("userID", userID)
	})

	payload := dto.PayCheckoutSessionRequest{WalletID: walletID}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/checkout/sessions/"+sessionID+"/pay", bytes.NewReader(mustMarshal(t, payload)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d (body: %s)", http.StatusOK, w.Code, w.Body.String())
	}

	var resp dto.PayCheckoutSessionResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if resp != *expectedResp {
		t.Fatalf("expected response %+v, got %+v", *expectedResp, resp)
	}
	if !svc.payCalled {
		t.Fatalf("expected PaySession to be called")
	}
	if svc.paySessionID != sessionID {
		t.Errorf("expected sessionID %q, got %q", sessionID, svc.paySessionID)
	}
	if svc.payUserID != userID {
		t.Errorf("expected userID %q, got %q", userID, svc.payUserID)
	}
	if svc.payReq.WalletID != walletID {
		t.Errorf("expected walletID %q, got %q", walletID, svc.payReq.WalletID)
	}
}

// --- 5. Concurrency Stress Test ---

func TestChargeHandler_ProcessCharge_ConcurrencyStress(t *testing.T) {
	const numGoroutines = 30
	merchant := newTestMerchant()

	svc := &mockChargeService{
		processCharge: func(ctx context.Context, m *models.Merchant, key string, req *dto.ChargeRequest) (*dto.ChargeResponse, int, error) {
			return &dto.ChargeResponse{
				Success:       true,
				TransactionID: "trx_" + key,
				Status:        "SUCCEEDED",
				FailureReason: "",
			}, http.StatusOK, nil
		},
	}
	h := handlers.NewChargeHandler(svc)
	router := newChargeRouter(h, func(c *gin.Context) {
		c.Set("merchant", merchant)
	})

	ready := make(chan struct{})
	errCh := make(chan string, numGoroutines)
	var wg sync.WaitGroup
	wg.Add(numGoroutines)

	for i := 0; i < numGoroutines; i++ {
		i := i
		go func() {
			defer wg.Done()
			idemKey := fmt.Sprintf("idem-stress-%02d", i)
			payload := dto.ChargeRequest{
				Amount:         int64(1000 + i),
				Currency:       "TRY",
				CardNumber:     "4111111111111111",
				CardHolderName: fmt.Sprintf("Stress User %02d", i),
				ExpireMonth:    "12",
				ExpireYear:     "2030",
				CVV:            "123",
			}
			body, err := json.Marshal(payload)
			if err != nil {
				errCh <- fmt.Sprintf("goroutine %d marshal error: %v", i, err)
				return
			}

			req := httptest.NewRequest(http.MethodPost, "/api/v1/charges", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", idemKey)
			w := httptest.NewRecorder()

			<-ready
			router.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				errCh <- fmt.Sprintf("goroutine %d expected status 200, got %d (body: %s)", i, w.Code, w.Body.String())
				return
			}
			var resp dto.ChargeResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				errCh <- fmt.Sprintf("goroutine %d unmarshal error: %v", i, err)
				return
			}
			expectedTrx := "trx_" + idemKey
			if !resp.Success || resp.Status != "SUCCEEDED" || resp.TransactionID != expectedTrx {
				errCh <- fmt.Sprintf("goroutine %d unexpected response %+v (want trx=%s)", i, resp, expectedTrx)
			}
		}()
	}

	close(ready)
	wg.Wait()
	close(errCh)

	for msg := range errCh {
		t.Error(msg)
	}

	calls := svc.snapshotCalls()
	if len(calls) != numGoroutines {
		t.Fatalf("expected %d service calls, got %d", numGoroutines, len(calls))
	}

	seenKeys := make(map[string]bool, numGoroutines)
	for _, call := range calls {
		if call.merchant != merchant {
			t.Errorf("unexpected merchant pointer %p", call.merchant)
		}
		if seenKeys[call.idempotencyKey] {
			t.Errorf("duplicate idempotency key observed: %q", call.idempotencyKey)
		}
		seenKeys[call.idempotencyKey] = true
	}

	for i := 0; i < numGoroutines; i++ {
		want := fmt.Sprintf("idem-stress-%02d", i)
		if !seenKeys[want] {
			t.Errorf("missing idempotency key %q in recorded service calls", want)
		}
	}
}
