package notifications

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func silenceLogs(t *testing.T) {
	t.Helper()
	orig := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() {
		log.SetOutput(orig)
	})
}

func waitForDone(t *testing.T, done <-chan struct{}, timeout time.Duration, desc string) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		t.Fatalf("timed out after %v waiting for %s (possible deadlock or blocking send)", timeout, desc)
	}
}

func TestHub_RegisterAndSendToUser_Online(t *testing.T) {
	tests := []struct {
		name   string
		userID string
		msg    string
	}{
		{
			name:   "plain text",
			userID: "user-1",
			msg:    "hello world",
		},
		{
			name:   "empty message",
			userID: "user-2",
			msg:    "",
		},
		{
			name:   "json payload",
			userID: "user-3",
			msg:    `{"type":"INFO","title":"Hi","message":"Test"}`,
		},
		{
			name:   "unicode and newlines",
			userID: "user-4",
			msg:    "Merhaba Dünya\nLine 2\t🚀",
		},
		{
			name:   "large message",
			userID: "user-5",
			msg:    strings.Repeat("x", 64*1024),
		},
		{
			name:   "empty userID",
			userID: "",
			msg:    "empty-id-msg",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHub()
			ch := h.Register(tc.userID)
			t.Cleanup(func() {
				h.Unregister(tc.userID)
			})

			if gotCap := cap(ch); gotCap != 10 {
				t.Fatalf("expected channel buffer capacity 10, got %d", gotCap)
			}

			if ok := h.SendToUser(tc.userID, tc.msg); !ok {
				t.Fatalf("expected SendToUser to return true for online user %q", tc.userID)
			}

			select {
			case got, open := <-ch:
				if !open {
					t.Fatalf("expected channel to remain open for user %q", tc.userID)
				}
				if got != tc.msg {
					t.Fatalf("expected message %q, got %q", tc.msg, got)
				}
			case <-time.After(time.Second):
				t.Fatalf("timed out waiting for message for user %q", tc.userID)
			}
		})
	}
}

func TestHub_SendToUser_Offline(t *testing.T) {
	h := NewHub()

	if ok := h.SendToUser("never-registered", "msg"); ok {
		t.Fatal("expected SendToUser to return false for never-registered user")
	}

	h.Register("user-1")
	h.Unregister("user-1")

	if ok := h.SendToUser("user-1", "msg-after-unregister"); ok {
		t.Fatal("expected SendToUser to return false after Unregister")
	}
}

func TestHub_Register_ReregisterClosesOldAndRoutesToNew(t *testing.T) {
	h := NewHub()
	const userID = "user-reconn"

	oldCh := h.Register(userID)
	if ok := h.SendToUser(userID, "before-reregister"); !ok {
		t.Fatal("expected SendToUser to succeed on initial channel")
	}

	newCh := h.Register(userID)
	if newCh == oldCh {
		t.Fatal("expected re-registration to allocate a new channel")
	}

	// Buffered message written before re-register can still be drained, then channel must be closed.
	select {
	case msg, ok := <-oldCh:
		if !ok {
			t.Fatal("expected unread buffered message on oldCh before close signal")
		}
		if msg != "before-reregister" {
			t.Fatalf("expected %q on oldCh, got %q", "before-reregister", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out draining buffered message from oldCh")
	}

	select {
	case msg, ok := <-oldCh:
		if ok {
			t.Fatalf("expected oldCh to be closed after re-registration, but received %q", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out verifying oldCh is closed")
	}

	// New messages must arrive on newCh.
	if ok := h.SendToUser(userID, "after-reregister"); !ok {
		t.Fatal("expected SendToUser to succeed on new channel")
	}

	select {
	case msg, ok := <-newCh:
		if !ok {
			t.Fatal("expected newCh to remain open")
		}
		if msg != "after-reregister" {
			t.Fatalf("expected %q on newCh, got %q", "after-reregister", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for message on newCh")
	}

	// Unregistering closes newCh as well.
	h.Unregister(userID)
	select {
	case _, ok := <-newCh:
		if ok {
			t.Fatal("expected newCh to be closed after Unregister")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out verifying newCh is closed")
	}
}

func TestHub_Register_ReregisterEmptyOldChannelClosed(t *testing.T) {
	h := NewHub()
	const userID = "user-empty-old"

	oldCh := h.Register(userID)
	newCh := h.Register(userID)
	t.Cleanup(func() {
		h.Unregister(userID)
	})

	if _, ok := <-oldCh; ok {
		t.Fatal("expected empty oldCh to be closed immediately after re-registration")
	}

	if ok := h.SendToUser(userID, "new-msg"); !ok {
		t.Fatal("expected SendToUser to deliver to newCh")
	}

	select {
	case got := <-newCh:
		if got != "new-msg" {
			t.Fatalf("expected %q, got %q", "new-msg", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for message on newCh")
	}
}

func TestHub_Unregister_EdgeCases(t *testing.T) {
	h := NewHub()

	// Unregistering a user that never existed must not panic.
	h.Unregister("non-existent")

	// Register user A and user B to verify isolation.
	chA := h.Register("user-a")
	chB := h.Register("user-b")

	// Double and triple unregister on user A must not panic.
	h.Unregister("user-a")
	h.Unregister("user-a")
	h.Unregister("user-a")

	if _, ok := <-chA; ok {
		t.Fatal("expected chA to be closed after Unregister")
	}

	// User B must remain completely unaffected.
	if ok := h.SendToUser("user-b", "still-online"); !ok {
		t.Fatal("expected user-b to remain online after unregistering user-a")
	}
	select {
	case got, ok := <-chB:
		if !ok || got != "still-online" {
			t.Fatalf("expected (%q, true) on chB, got (%q, %v)", "still-online", got, ok)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out reading from chB")
	}

	h.Unregister("user-b")
}

func TestHub_SendToUser_BufferOverflow(t *testing.T) {
	h := NewHub()
	const userID = "slow-user"
	const bufCap = 10

	ch := h.Register(userID)
	otherCh := h.Register("fast-user")
	t.Cleanup(func() {
		h.Unregister(userID)
		h.Unregister("fast-user")
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		// First 10 messages must succeed.
		for i := 0; i < bufCap; i++ {
			msg := fmt.Sprintf("msg-%d", i)
			if ok := h.SendToUser(userID, msg); !ok {
				t.Errorf("expected send %d to succeed before buffer full", i)
			}
		}

		// Next 10 messages must return false immediately without blocking.
		for i := bufCap; i < bufCap*2; i++ {
			msg := fmt.Sprintf("overflow-%d", i)
			if ok := h.SendToUser(userID, msg); ok {
				t.Errorf("expected send %d to return false when buffer is full", i)
			}
		}
	}()

	waitForDone(t, done, 2*time.Second, "buffer overflow sends")

	// Another user's channel must not be impacted by slow-user's full buffer.
	if ok := h.SendToUser("fast-user", "unblocked"); !ok {
		t.Fatal("expected send to fast-user to succeed while slow-user buffer is full")
	}
	if got := <-otherCh; got != "unblocked" {
		t.Fatalf("expected %q for fast-user, got %q", "unblocked", got)
	}

	// Verify FIFO ordering of the 10 buffered messages (overflow messages dropped).
	for i := 0; i < bufCap; i++ {
		expected := fmt.Sprintf("msg-%d", i)
		select {
		case got := <-ch:
			if got != expected {
				t.Fatalf("message %d: expected %q, got %q", i, expected, got)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out reading buffered message %d", i)
		}
	}

	// Channel should now accept new messages again.
	if ok := h.SendToUser(userID, "after-drain"); !ok {
		t.Fatal("expected send to succeed after draining full buffer")
	}
	if got := <-ch; got != "after-drain" {
		t.Fatalf("expected %q after drain, got %q", "after-drain", got)
	}
}

func TestHub_HighConcurrencyStress(t *testing.T) {
	h := NewHub()
	users := []string{"u-0", "u-1", "u-2", "u-3", "u-4"}

	const (
		registrars    = 20
		unregisterers = 20
		senders       = 30
		iterations    = 500
	)

	var (
		workersWG   sync.WaitGroup
		readersWG   sync.WaitGroup
		panicCount  atomic.Int64
		sendOKCount atomic.Int64
		sendFail    atomic.Int64
	)

	panics := make(chan any, registrars+unregisterers+senders)
	start := make(chan struct{})

	recordPanic := func() {
		if r := recover(); r != nil {
			panicCount.Add(1)
			select {
			case panics <- r:
			default:
			}
		}
	}

	for g := 0; g < registrars; g++ {
		workersWG.Add(1)
		go func(id int) {
			defer workersWG.Done()
			defer recordPanic()
			<-start
			for i := 0; i < iterations; i++ {
				uid := users[(id+i)%len(users)]
				ch := h.Register(uid)
				// Spawn a drainer that exits once Hub closes ch.
				readersWG.Add(1)
				go func(c chan string) {
					defer readersWG.Done()
					for range c {
					}
				}(ch)
			}
		}(g)
	}

	for g := 0; g < unregisterers; g++ {
		workersWG.Add(1)
		go func(id int) {
			defer workersWG.Done()
			defer recordPanic()
			<-start
			for i := 0; i < iterations; i++ {
				uid := users[(id+i*3)%len(users)]
				h.Unregister(uid)
			}
		}(g)
	}

	for g := 0; g < senders; g++ {
		workersWG.Add(1)
		go func(id int) {
			defer workersWG.Done()
			defer recordPanic()
			<-start
			for i := 0; i < iterations; i++ {
				uid := users[(id+i*7)%len(users)]
				if h.SendToUser(uid, fmt.Sprintf("g%d-i%d", id, i)) {
					sendOKCount.Add(1)
				} else {
					sendFail.Add(1)
				}
			}
		}(g)
	}

	// Release all 70 goroutines simultaneously.
	close(start)

	workersDone := make(chan struct{})
	go func() {
		workersWG.Wait()
		close(workersDone)
	}()
	waitForDone(t, workersDone, 15*time.Second, "concurrent Hub stress workers")

	// Close any channels still registered so all reader goroutines exit cleanly.
	for _, uid := range users {
		h.Unregister(uid)
	}

	readersDone := make(chan struct{})
	go func() {
		readersWG.Wait()
		close(readersDone)
	}()
	waitForDone(t, readersDone, 5*time.Second, "stress test channel drainers")

	close(panics)
	if count := panicCount.Load(); count > 0 {
		var sample any
		for p := range panics {
			sample = p
			break
		}
		t.Fatalf("detected %d panic(s) under concurrent Hub stress; first panic: %v", count, sample)
	}

	totalSends := sendOKCount.Load() + sendFail.Load()
	expectedSends := int64(senders * iterations)
	if totalSends != expectedSends {
		t.Fatalf("expected %d total sends, got %d", expectedSends, totalSends)
	}
}

func TestHub_HighConcurrencySingleHotUser(t *testing.T) {
	h := NewHub()
	const userID = "hot-user"

	const (
		registrars    = 20
		unregisterers = 20
		senders       = 20
		iterations    = 400
	)

	var (
		workersWG  sync.WaitGroup
		readersWG  sync.WaitGroup
		panicCount atomic.Int64
	)
	panics := make(chan any, registrars+unregisterers+senders)
	start := make(chan struct{})

	recordPanic := func() {
		if r := recover(); r != nil {
			panicCount.Add(1)
			select {
			case panics <- r:
			default:
			}
		}
	}

	for g := 0; g < registrars; g++ {
		workersWG.Add(1)
		go func() {
			defer workersWG.Done()
			defer recordPanic()
			<-start
			for i := 0; i < iterations; i++ {
				ch := h.Register(userID)
				readersWG.Add(1)
				go func(c chan string) {
					defer readersWG.Done()
					for range c {
					}
				}(ch)
			}
		}()
	}

	for g := 0; g < unregisterers; g++ {
		workersWG.Add(1)
		go func() {
			defer workersWG.Done()
			defer recordPanic()
			<-start
			for i := 0; i < iterations; i++ {
				h.Unregister(userID)
			}
		}()
	}

	for g := 0; g < senders; g++ {
		workersWG.Add(1)
		go func(id int) {
			defer workersWG.Done()
			defer recordPanic()
			<-start
			for i := 0; i < iterations; i++ {
				h.SendToUser(userID, fmt.Sprintf("hot-%d-%d", id, i))
			}
		}(g)
	}

	close(start)

	workersDone := make(chan struct{})
	go func() {
		workersWG.Wait()
		close(workersDone)
	}()
	waitForDone(t, workersDone, 15*time.Second, "single hot user stress workers")

	h.Unregister(userID)

	readersDone := make(chan struct{})
	go func() {
		readersWG.Wait()
		close(readersDone)
	}()
	waitForDone(t, readersDone, 5*time.Second, "single hot user channel drainers")

	close(panics)
	if count := panicCount.Load(); count > 0 {
		var sample any
		for p := range panics {
			sample = p
			break
		}
		t.Fatalf("detected %d panic(s) on single hot user; first panic: %v", count, sample)
	}
}

func TestNotificationService_NotifyUser_OnlineValidJSON(t *testing.T) {
	silenceLogs(t)

	tests := []struct {
		name  string
		event *NotificationEvent
	}{
		{
			name: "standard transaction alert",
			event: &NotificationEvent{
				UserID:      "user-100",
				TargetEmail: "alice@example.com",
				Type:        "TRANSFER_RECEIVED",
				Title:       "Money Received",
				Message:     "You received 250.00 USD",
			},
		},
		{
			name: "empty payload fields",
			event: &NotificationEvent{
				UserID:      "user-101",
				TargetEmail: "",
				Type:        "",
				Title:       "",
				Message:     "",
			},
		},
		{
			name: "special characters and unicode",
			event: &NotificationEvent{
				UserID:      "user-102",
				TargetEmail: "bob@example.com",
				Type:        "ALERT",
				Title:       "Quote \"test\" & <tag>",
				Message:     "Line1\nLine2\t₺1,234.56 🔒",
			},
		},
	}

	hub := NewHub()
	ns := NewNotificationService(hub)

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ch := hub.Register(tc.event.UserID)
			t.Cleanup(func() {
				hub.Unregister(tc.event.UserID)
			})

			ns.NotifyUser(tc.event)

			var rawMsg string
			select {
			case rawMsg = <-ch:
			case <-time.After(time.Second):
				t.Fatalf("timed out waiting for notification on Hub channel for user %q", tc.event.UserID)
			}

			var payload NotificationPayload
			if err := json.Unmarshal([]byte(rawMsg), &payload); err != nil {
				t.Fatalf("expected valid JSON payload, got %q: %v", rawMsg, err)
			}

			if payload.Type != tc.event.Type {
				t.Errorf("expected type %q, got %q", tc.event.Type, payload.Type)
			}
			if payload.Title != tc.event.Title {
				t.Errorf("expected title %q, got %q", tc.event.Title, payload.Title)
			}
			if payload.Message != tc.event.Message {
				t.Errorf("expected message %q, got %q", tc.event.Message, payload.Message)
			}

			// Verify exact JSON schema keys.
			var fields map[string]any
			if err := json.Unmarshal([]byte(rawMsg), &fields); err != nil {
				t.Fatalf("failed to unmarshal payload into map: %v", err)
			}
			if len(fields) != 3 {
				t.Fatalf("expected exactly 3 JSON keys (type, title, message), got %d: %v", len(fields), fields)
			}
			for _, key := range []string{"type", "title", "message"} {
				if _, ok := fields[key]; !ok {
					t.Errorf("missing expected JSON key %q in %q", key, rawMsg)
				}
			}
		})
	}
}

func TestNotificationService_NotifyUser_OfflineGraceful(t *testing.T) {
	silenceLogs(t)

	hub := NewHub()
	ns := NewNotificationService(hub)

	done := make(chan struct{})
	go func() {
		defer close(done)
		ns.NotifyUser(&NotificationEvent{
			UserID:      "offline-user",
			TargetEmail: "offline@example.com",
			Type:        "INFO",
			Title:       "Welcome",
			Message:     "Sent while offline",
		})

		// Register and unregister, then notify again.
		hub.Register("went-offline")
		hub.Unregister("went-offline")
		ns.NotifyUser(&NotificationEvent{
			UserID:      "went-offline",
			TargetEmail: "gone@example.com",
			Type:        "WARN",
			Title:       "Missed",
			Message:     "Sent after disconnect",
		})
	}()

	waitForDone(t, done, 2*time.Second, "offline NotifyUser calls")
}

func TestNotificationService_NotifyUser_BurstFullEmailQueueDeterministic(t *testing.T) {
	silenceLogs(t)

	const (
		queueCap = 100
		burst    = 150
		userID   = "burst-user"
	)

	hub := NewHub()
	ch := hub.Register(userID)
	t.Cleanup(func() {
		hub.Unregister(userID)
	})

	// Construct without starting startEmailWorker so emailQueue deterministically fills to capacity.
	ns := &NotificationService{
		hub:        hub,
		emailQueue: make(chan *NotificationEvent, queueCap),
	}

	var wg sync.WaitGroup
	start := make(chan struct{})

	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			ns.NotifyUser(&NotificationEvent{
				UserID:      userID,
				TargetEmail: fmt.Sprintf("user%d@example.com", idx),
				Type:        "BURST",
				Title:       fmt.Sprintf("Title %d", idx),
				Message:     fmt.Sprintf("Message %d", idx),
			})
		}(i)
	}

	close(start)

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	waitForDone(t, done, 5*time.Second, "150 concurrent NotifyUser calls with non-draining full emailQueue")

	if gotLen := len(ns.emailQueue); gotLen != queueCap {
		t.Fatalf("expected emailQueue to be completely full (%d), got %d", queueCap, gotLen)
	}

	// Online user Hub channel should have filled to capacity (10) without blocking.
	if gotChLen := len(ch); gotChLen != 10 {
		t.Fatalf("expected user Hub channel to be full (10), got %d", gotChLen)
	}

	// Every delivered Hub message must be valid JSON.
	for i := 0; i < 10; i++ {
		raw := <-ch
		var payload NotificationPayload
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			t.Fatalf("delivered message %d is invalid JSON %q: %v", i, raw, err)
		}
		if payload.Type != "BURST" {
			t.Fatalf("expected type %q, got %q", "BURST", payload.Type)
		}
	}

	// Sending one more notification while emailQueue is already at 100/100 must still deliver to Hub and return.
	singleDone := make(chan struct{})
	go func() {
		defer close(singleDone)
		ns.NotifyUser(&NotificationEvent{
			UserID:      userID,
			TargetEmail: "extra@example.com",
			Type:        "EXTRA",
			Title:       "Still Delivered",
			Message:     "Email skipped gracefully",
		})
	}()
	waitForDone(t, singleDone, time.Second, "NotifyUser with pre-filled emailQueue")

	select {
	case raw := <-ch:
		var payload NotificationPayload
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			t.Fatalf("extra delivered message is invalid JSON %q: %v", raw, err)
		}
		if payload.Type != "EXTRA" {
			t.Fatalf("expected type %q, got %q", "EXTRA", payload.Type)
		}
	case <-time.After(time.Second):
		t.Fatal("expected extra notification to be delivered to online Hub channel even when emailQueue is full")
	}
}

func TestNotificationService_NotifyUser_BurstWithWorker(t *testing.T) {
	silenceLogs(t)

	const (
		burst  = 150
		userID = "burst-worker-user"
	)

	hub := NewHub()
	ns := NewNotificationService(hub)
	ch := hub.Register(userID)

	var (
		received atomic.Int64
		badJSON  atomic.Int64
		readerWG sync.WaitGroup
	)
	readerWG.Add(1)
	go func() {
		defer readerWG.Done()
		for raw := range ch {
			var payload NotificationPayload
			if err := json.Unmarshal([]byte(raw), &payload); err != nil || payload.Type != "BURST_WORKER" {
				badJSON.Add(1)
			}
			received.Add(1)
		}
	}()

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			ns.NotifyUser(&NotificationEvent{
				UserID:      userID,
				TargetEmail: fmt.Sprintf("worker%d@example.com", idx),
				Type:        "BURST_WORKER",
				Title:       fmt.Sprintf("Title %d", idx),
				Message:     fmt.Sprintf("Message %d", idx),
			})
		}(i)
	}

	close(start)

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	waitForDone(t, done, 5*time.Second, "150 concurrent NotifyUser calls with active email worker")

	hub.Unregister(userID)

	readerDone := make(chan struct{})
	go func() {
		readerWG.Wait()
		close(readerDone)
	}()
	waitForDone(t, readerDone, 2*time.Second, "burst worker Hub channel reader")

	if gotBad := badJSON.Load(); gotBad > 0 {
		t.Fatalf("received %d malformed or unexpected JSON payloads", gotBad)
	}
	if gotRecv := received.Load(); gotRecv == 0 {
		t.Fatal("expected at least one notification to be delivered to online user during burst")
	}
}
