package worker

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iamtbay/tyr-fintech/internal/dto"
)

const expectedMerchantUserAgent = "TyrFintech-Webhook-Dispatcher/2.0 (RabbitMQ-Durable)"

type capturedRequest struct {
	method  string
	headers http.Header
	body    []byte
	readErr error
}

func sampleMerchantEvent(webhookURL string) *dto.MerchantWebhookEvent {
	return &dto.MerchantWebhookEvent{
		Event:         "checkout.payment.succeeded",
		TransactionID: "tx_01JXYZ1234567890",
		SessionID:     "cs_01JXYZ0987654321",
		OrderID:       "order-42",
		Amount:        25000,
		Currency:      "TRY",
		Status:        "SUCCEEDED",
		WebhookURL:    webhookURL,
		Timestamp:     1735123456,
	}
}

func sampleTransactionEvent() *dto.TransactionWebhookEvent {
	return &dto.TransactionWebhookEvent{
		TransactionID:    "tx_transfer_987654",
		FromWalletNumber: 10000001,
		ToWalletNumber:   10000002,
		Amount:           150000,
		Status:           "COMPLETED",
	}
}

func drainMerchantWebhookQueue() []*dto.MerchantWebhookEvent {
	var drained []*dto.MerchantWebhookEvent
	for {
		select {
		case evt := <-MerchantWebHookQueue:
			drained = append(drained, evt)
		default:
			return drained
		}
	}
}

func withNilRabbitMQClient(t *testing.T) {
	t.Helper()
	prev := globalRabbitMQClient
	globalRabbitMQClient = nil
	t.Cleanup(func() {
		globalRabbitMQClient = prev
	})
}

func TestSendMerchantWebhook_HMACSignature(t *testing.T) {
	var receivedSig string
	var receivedBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedSig = r.Header.Get("X-TyrFintech-Signature")
		receivedBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	evt := sampleMerchantEvent(srv.URL)

	t.Run("no signature header when WEBHOOK_SECRET is unset", func(t *testing.T) {
		t.Setenv("WEBHOOK_SECRET", "")
		receivedSig = ""
		receivedBody = nil

		if err := sendMerchantWebhook(evt, 1); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if receivedSig != "" {
			t.Fatalf("expected empty X-TyrFintech-Signature, got %q", receivedSig)
		}
	})

	t.Run("valid sha256 HMAC header when WEBHOOK_SECRET is set", func(t *testing.T) {
		secret := "whsec_test_secret_123"
		t.Setenv("WEBHOOK_SECRET", secret)
		receivedSig = ""
		receivedBody = nil

		if err := sendMerchantWebhook(evt, 1); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(receivedBody)
		want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		if receivedSig != want {
			t.Fatalf("X-TyrFintech-Signature = %q, want %q", receivedSig, want)
		}
	})
}

func TestSendMerchantWebhook_Success(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		attempt    int32
		respBody   string
	}{
		{
			name:       "200 OK attempt 1",
			statusCode: http.StatusOK,
			attempt:    1,
			respBody:   `{"received":true}`,
		},
		{
			name:       "201 Created attempt 2",
			statusCode: http.StatusCreated,
			attempt:    2,
			respBody:   `{"id":"evt_1"}`,
		},
		{
			name:       "202 Accepted attempt 3",
			statusCode: http.StatusAccepted,
			attempt:    3,
			respBody:   `accepted`,
		},
		{
			name:       "204 No Content attempt 4",
			statusCode: http.StatusNoContent,
			attempt:    4,
			respBody:   "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			capturedCh := make(chan capturedRequest, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, readErr := io.ReadAll(r.Body)
				capturedCh <- capturedRequest{
					method:  r.Method,
					headers: r.Header.Clone(),
					body:    body,
					readErr: readErr,
				}
				w.WriteHeader(tc.statusCode)
				if tc.respBody != "" {
					_, _ = w.Write([]byte(tc.respBody))
				}
			}))
			defer srv.Close()

			event := sampleMerchantEvent(srv.URL)
			if err := sendMerchantWebhook(event, tc.attempt); err != nil {
				t.Fatalf("sendMerchantWebhook() unexpected error: %v", err)
			}

			var req capturedRequest
			select {
			case req = <-capturedCh:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for webhook server to capture request")
			}

			if req.readErr != nil {
				t.Fatalf("failed reading request body: %v", req.readErr)
			}
			if req.method != http.MethodPost {
				t.Errorf("method = %q, want %q", req.method, http.MethodPost)
			}

			wantHeaders := map[string]string{
				"Content-Type":                  "application/json",
				"User-Agent":                    expectedMerchantUserAgent,
				"X-TyrFintech-Event":            event.Event,
				"X-TyrFintech-Delivery-Attempt": strconv.Itoa(int(tc.attempt)),
			}
			for key, want := range wantHeaders {
				if got := req.headers.Get(key); got != want {
					t.Errorf("header %q = %q, want %q", key, got, want)
				}
			}

			var decoded dto.MerchantWebhookEvent
			if err := json.Unmarshal(req.body, &decoded); err != nil {
				t.Fatalf("failed to unmarshal request body %q: %v", string(req.body), err)
			}
			if decoded != *event {
				t.Errorf("decoded event = %+v, want %+v", decoded, *event)
			}
		})
	}
}

func TestSendMerchantWebhook_HTTPErrors(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		respBody   string
	}{
		{name: "300 Multiple Choices boundary", statusCode: http.StatusMultipleChoices, respBody: "multiple"},
		{name: "400 Bad Request", statusCode: http.StatusBadRequest, respBody: "bad request"},
		{name: "401 Unauthorized", statusCode: http.StatusUnauthorized, respBody: "unauthorized"},
		{name: "403 Forbidden", statusCode: http.StatusForbidden, respBody: "forbidden"},
		{name: "404 Not Found", statusCode: http.StatusNotFound, respBody: "not found"},
		{name: "429 Too Many Requests", statusCode: http.StatusTooManyRequests, respBody: "rate limited"},
		{name: "500 Internal Server Error", statusCode: http.StatusInternalServerError, respBody: "internal error"},
		{name: "502 Bad Gateway", statusCode: http.StatusBadGateway, respBody: "bad gateway"},
		{name: "503 Service Unavailable", statusCode: http.StatusServiceUnavailable, respBody: "unavailable"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.respBody))
			}))
			defer srv.Close()

			event := sampleMerchantEvent(srv.URL)
			err := sendMerchantWebhook(event, 1)
			if err == nil {
				t.Fatalf("sendMerchantWebhook() expected error for HTTP %d, got nil", tc.statusCode)
			}

			wantSubstr := fmt.Sprintf("HTTP %d", tc.statusCode)
			if !strings.Contains(err.Error(), wantSubstr) {
				t.Errorf("error = %q, want substring %q", err.Error(), wantSubstr)
			}
		})
	}
}

func TestSendMerchantWebhook_EmptyURL(t *testing.T) {
	event := sampleMerchantEvent("")
	if err := sendMerchantWebhook(event, 1); err != nil {
		t.Fatalf("sendMerchantWebhook() with empty URL = %v, want nil", err)
	}
}

func TestSendMerchantWebhook_InvalidURL(t *testing.T) {
	event := sampleMerchantEvent("://invalid-url")
	err := sendMerchantWebhook(event, 1)
	if err == nil {
		t.Fatal("sendMerchantWebhook() with invalid URL returned nil, want error")
	}
	if !strings.Contains(err.Error(), "failed to create request") {
		t.Errorf("error = %q, want substring %q", err.Error(), "failed to create request")
	}
}

func TestSendMerchantWebhook_UnreachableServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	closedURL := srv.URL
	srv.Close()

	event := sampleMerchantEvent(closedURL)
	err := sendMerchantWebhook(event, 2)
	if err == nil {
		t.Fatal("sendMerchantWebhook() to closed server returned nil, want network error")
	}
	if !strings.Contains(err.Error(), "network delivery error") {
		t.Errorf("error = %q, want substring %q", err.Error(), "network delivery error")
	}
}

func TestSendMerchantWebhook_ConcurrentDeliveries(t *testing.T) {
	const totalRequests = 50
	var received atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		received.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	var wg sync.WaitGroup
	errs := make(chan error, totalRequests)

	for i := 0; i < totalRequests; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			event := sampleMerchantEvent(srv.URL)
			event.OrderID = fmt.Sprintf("order-%d", idx)
			if err := sendMerchantWebhook(event, int32((idx%3)+1)); err != nil {
				errs <- fmt.Errorf("request %d failed: %w", idx, err)
			}
		}(i)
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		t.Error(err)
	}
	if got := received.Load(); got != totalRequests {
		t.Errorf("server received %d requests, want %d", got, totalRequests)
	}
}

func TestEnqueueMerchantWebhook_Single(t *testing.T) {
	withNilRabbitMQClient(t)
	drainMerchantWebhookQueue()
	t.Cleanup(func() {
		drainMerchantWebhookQueue()
	})

	event := sampleMerchantEvent("https://merchant.example.com/webhooks/payments")
	EnqueueMerchantWebhook(event)

	select {
	case got := <-MerchantWebHookQueue:
		if got == nil {
			t.Fatal("dequeued nil event, want non-nil")
		}
		if *got != *event {
			t.Errorf("dequeued event = %+v, want %+v", *got, *event)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("timed out waiting for event in MerchantWebHookQueue")
	}

	if leftover := drainMerchantWebhookQueue(); len(leftover) != 0 {
		t.Errorf("expected queue to be empty, found %d leftover event(s)", len(leftover))
	}
}

func TestEnqueueMerchantWebhook_BurstStress(t *testing.T) {
	withNilRabbitMQClient(t)
	drainMerchantWebhookQueue()
	t.Cleanup(func() {
		drainMerchantWebhookQueue()
	})

	const burstCount = 150
	if burstCount <= cap(MerchantWebHookQueue) {
		t.Fatalf("burstCount (%d) must exceed MerchantWebHookQueue capacity (%d)", burstCount, cap(MerchantWebHookQueue))
	}

	start := make(chan struct{})
	done := make(chan struct{})
	var wg sync.WaitGroup

	for i := 0; i < burstCount; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			event := sampleMerchantEvent("https://merchant.example.com/webhooks/burst")
			event.OrderID = fmt.Sprintf("burst-order-%d", idx)
			<-start
			EnqueueMerchantWebhook(event)
		}(i)
	}

	close(start)

	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("EnqueueMerchantWebhook blocked during burst of %d concurrent enqueues", burstCount)
	}

	drained := drainMerchantWebhookQueue()
	wantQueued := cap(MerchantWebHookQueue)
	if len(drained) != wantQueued {
		t.Fatalf("queued event count = %d, want %d (channel capacity)", len(drained), wantQueued)
	}

	seen := make(map[string]struct{}, len(drained))
	for _, evt := range drained {
		if evt == nil {
			t.Fatal("encountered nil event in MerchantWebHookQueue")
		}
		if _, dup := seen[evt.OrderID]; dup {
			t.Errorf("duplicate OrderID found in queue: %q", evt.OrderID)
		}
		seen[evt.OrderID] = struct{}{}
	}
}

func TestSendWebhook_UnsetEnv(t *testing.T) {
	t.Setenv("DEFAULT_WEBHOOK_URL", "")
	// Must safely no-op without panicking.
	sendWebhook(sampleTransactionEvent())
}

func TestSendWebhook_Success(t *testing.T) {
	capturedCh := make(chan capturedRequest, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		capturedCh <- capturedRequest{
			method:  r.Method,
			headers: r.Header.Clone(),
			body:    body,
			readErr: readErr,
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("DEFAULT_WEBHOOK_URL", srv.URL)
	tx := sampleTransactionEvent()
	sendWebhook(tx)

	var req capturedRequest
	select {
	case req = <-capturedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for default webhook server to receive request")
	}

	if req.readErr != nil {
		t.Fatalf("failed reading request body: %v", req.readErr)
	}
	if req.method != http.MethodPost {
		t.Errorf("method = %q, want %q", req.method, http.MethodPost)
	}
	if got := req.headers.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want %q", got, "application/json")
	}

	var decoded dto.TransactionWebhookEvent
	if err := json.Unmarshal(req.body, &decoded); err != nil {
		t.Fatalf("failed to unmarshal request body %q: %v", string(req.body), err)
	}
	if decoded != *tx {
		t.Errorf("decoded transaction webhook = %+v, want %+v", decoded, *tx)
	}
}

func TestSendWebhook_UnreachableURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	closedURL := srv.URL
	srv.Close()

	t.Setenv("DEFAULT_WEBHOOK_URL", closedURL)
	// Must handle network error gracefully without panicking.
	sendWebhook(sampleTransactionEvent())
}

func TestSendWebhook_ServerErrorDoesNotPanic(t *testing.T) {
	var hit atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		hit.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	t.Setenv("DEFAULT_WEBHOOK_URL", srv.URL)
	sendWebhook(sampleTransactionEvent())

	if got := hit.Load(); got != 1 {
		t.Errorf("server hit count = %d, want 1", got)
	}
}
