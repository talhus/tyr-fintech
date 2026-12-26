# Tyr Fintech

## Live Demo

**Live URL:** https://tyraft.talhus.dev — B2B payment gateway and double-entry ledger powering hosted checkout for [Foodeli](https://foodeli.talhus.dev).

**Quick Try (30s):**
- **Wallet & Cards:** Register at `/login` to create `TRY`/`USD`/`EUR` wallets, issue or freeze virtual cards, and run transfers with live SSE notifications.
- **Hosted Checkout:** Place an order on [Foodeli](https://foodeli.talhus.dev) and complete payment with your TyrFintech wallet on `/checkout`.
- **API & Health:** Verify uptime at `GET /health`, or test idempotent `POST /api/v1/charges` with test cards ending in `0000` (success), `5001` (insufficient funds), or `5002` (expired).

Tyr Fintech is a multi-currency digital wallet, B2B payment gateway, and hosted checkout platform. It combines a Go (Gin-Gonic) backend built around ACID PostgreSQL transactions, balanced double-entry ledger bookkeeping, AES-256-GCM field-level encryption, Redis distributed caching and rate limiting, and durable RabbitMQ messaging with a React 19 single-page application (SPA) featuring real-time Server-Sent Events (SSE) and Prometheus/Grafana observability.

---

## System Architecture

```mermaid
flowchart TB
    subgraph Clients["Clients"]
        SPA["React 19 SPA (Vite / Nginx)"]
        Merchant["External Merchant Backend (e.g. Foodeli)"]
    end

    subgraph API["Go Backend (Gin-Gonic :8081)"]
        MW["CORS Whitelist / Prometheus / Redis Rate Limiter"]
        Auth["Auth Guards (HttpOnly JWT Cookie / SHA-256 API Key)"]
        Svc["Domain Services (Wallet / Card / Charge / Checkout)"]
        SSE["SSE Notification Hub"]
    end

    subgraph Data["Data and Messaging Infrastructure"]
        PG["PostgreSQL 16 (ACID + Double-Entry Ledger)"]
        RD["Redis 7 (Rate Limits + FX Cache-Aside)"]
        RMQ["RabbitMQ 3 (Topic Exchange: fintech.events)"]
        NQ["notifications_queue (binding: notifications.#)"]
        WQ["merchant_webhooks_queue (binding: webhook.merchant.#)"]
        DLQ["merchant_webhooks_dlq (DLX: fintech.events.dlx)"]
    end

    subgraph Obs["Observability"]
        Prom["Prometheus (:9090)"]
        Graf["Grafana (:3001)"]
    end

    SPA --> MW
    Merchant --> MW
    MW --> Auth
    Auth --> Svc
    Svc --> PG
    MW --> RD
    Svc --> RD
    Svc --> RMQ
    RMQ --> NQ
    RMQ --> WQ
    NQ --> SSE
    SSE --> SPA
    WQ -->|"HTTP POST (3 retries, backoff)"| Merchant
    WQ -->|"Max retries exceeded"| DLQ
    Prom -->|"Scrape /metrics (5s)"| API
    Graf --> Prom
```

---

## Core Engineering Highlights

### 1. B2B Payment Gateway and Double-Entry Ledger

* **Direct Card Charges (`POST /api/v1/charges`)**: Accepts minor currency units (`int64`), verifies Luhn checksum and expiry rules, runs deterministic test-card simulation, and prevents duplicate billing via HTTP `Idempotency-Key` response caching stored in `charge_idempotency`. Reusing an `Idempotency-Key` with different request parameters returns HTTP `409 Conflict`.
* **Balanced Double-Entry Bookkeeping**: Every successful settlement atomically inserts balanced debit and credit rows in PostgreSQL (`pgx.Tx`), updates system clearing/revenue accounts, and credits the merchant settlement wallet:

```mermaid
flowchart LR
    Gross["ACQUIRING_CLEARING (Debit: Gross Amount)"]
    Net["MERCHANT_PAYABLE (Credit: Amount - Fee)"]
    Fee["PLATFORM_FEE_REVENUE (Credit: Fee Basis Points)"]

    Gross --> Net
    Gross --> Fee
```

Invariant enforced on every settled charge:

```text
Total Debits = Total Credits
ACQUIRING_CLEARING (Debit) = MERCHANT_PAYABLE (Credit) + PLATFORM_FEE_REVENUE (Credit)
```

### 2. Hosted Checkout Engine ("Pay with TyrFintech")

* **Checkout Sessions (`POST /api/v1/checkout/sessions`)**: Merchants create time-bounded (`30m` TTL) checkout sessions returning a hosted `checkout_url`.
* **Hosted Payment UI (`/checkout?session_id=...`)**: Consumers sign in, inspect merchant and amount details, select a matching currency wallet, and authorize payment.
* **Atomic Settlement and Async Webhook Delivery**:

```mermaid
sequenceDiagram
    autonumber
    actor Customer
    participant Merchant as Merchant Backend
    participant Browser as Customer Browser
    participant API as Tyr Fintech API
    participant DB as PostgreSQL
    participant RMQ as RabbitMQ (DLQ Enabled)

    Customer->>Browser: Click Pay
    Browser->>Merchant: Create order
    Merchant->>API: POST /api/v1/checkout/sessions (Bearer API Key)
    API->>DB: Insert checkout_sessions (PENDING)
    API-->>Merchant: 201 Created (session_id, checkout_url)
    Merchant-->>Browser: Redirect to checkout_url

    Browser->>API: GET /api/v1/checkout/sessions/:session_id
    API-->>Browser: Merchant name, order ID, amount, currency
    Customer->>Browser: Select wallet and confirm
    Browser->>API: POST /api/v1/checkout/sessions/:session_id/pay (User JWT)

    API->>DB: BEGIN -> FOR UPDATE session and wallet -> Debit / Credit -> Mark PAID -> COMMIT
    API->>RMQ: Publish webhook.merchant.event (amqp.Persistent)
    API-->>Browser: 200 OK (redirect_url)
    Browser-->>Customer: Redirect back to merchant callback

    RMQ->>Merchant: POST webhook_url (retries 2s / 4s / 6s)
    Note over RMQ,Merchant: Permanently failing deliveries route to merchant_webhooks_dlq
```

### 3. Concurrency and Financial Integrity

* **Minor-Unit Integer Arithmetic**: Balances, transfer amounts, fees, and settlements use `int64` minor units (such as cents) to avoid binary floating-point drift in stored ledger values.
* **Deadlock-Safe Pessimistic Locking**: Wallet-to-wallet transfers (`TransactionRepository.Transfer`) sort `FromWalletNumber` and `ToWalletNumber` in ascending order before acquiring `SELECT ... FOR UPDATE` row locks, preventing circular deadlocks under concurrent bidirectional transfers.
* **Idempotency Keys**: Peer-to-peer transfers enforce uniqueness through `idempotency_keys` (`INSERT ... ON CONFLICT (key) DO NOTHING`), and B2B charges cache JSON responses in `charge_idempotency`.

### 4. Durable Messaging and Dead-Letter Queue (DLQ)

* **Isolated Topic Routing**: Exchange `fintech.events` (`topic`, durable) separates user SSE notifications (`notifications.#` bound to `notifications_queue`) from B2B merchant webhooks (`webhook.merchant.#` bound to `merchant_webhooks_queue`). Legacy wildcard `#` bindings are explicitly unbound on startup to prevent cross-consumption.
* **Persistent Retries and DLQ**: Merchant webhook messages use `amqp.Persistent` delivery, manual acknowledgments, QoS prefetch (`10`), up to 3 retry attempts with backoff (`2s`, `4s`, `6s`), and dead-letter routing via `fintech.events.dlx` into `merchant_webhooks_dlq`.
* **Optional HMAC-SHA256 Webhook Signing**: When `WEBHOOK_SECRET` is configured, outgoing merchant webhooks include an `X-TyrFintech-Signature: sha256=<hex>` header computed over the JSON request body.
* **Graceful Offline Fallback**: When RabbitMQ is unavailable in local development, webhook dispatch falls back to an in-memory buffered channel.

### 5. Security and Resilience

* **Field-Level AES-256-GCM Encryption**: Virtual card numbers (PAN) and CVVs are encrypted at rest with unique 12-byte random nonces before storage in PostgreSQL (`pkg/encryption`).
* **Authentication Separation**: Consumer sessions use HS256 JWTs stored in `HttpOnly`, `SameSite=Lax` cookies (`Secure=true` in production, with optional `COOKIE_DOMAIN`) and support `Authorization: Bearer` headers. B2B merchants authenticate with API keys hashed via SHA-256 prior to database lookup. Production mode also enables `gin.ReleaseMode`.
* **Distributed Rate Limiting (Redis)**: Fixed-window `INCR` / `EXPIRE` / `TTL` rate limiters (`5 req/min` on auth routes, `60 req/min` on B2B gateway routes, `100 req/min` on protected API routes and public checkout session reads) return HTTP `429` with `Retry-After`. If Redis is unreachable, the limiter fails open safely without panicking.
* **Cache-Aside Exchange Rates**: `CachedExchangeService` wraps the underlying `ExchangeRateProvider` with a 10-minute Redis cache layer.
* **CORS Origin Whitelisting**: Production mode restricts cross-origin access to `ALLOWED_ORIGINS`; development mode additionally permits `localhost` and `127.0.0.1` ports. Allowed headers include `Idempotency-Key`, `X-Idempotency-Key`, and `X-TyrFintech-Signature`.

### 6. Observability

* **Prometheus Exporter (`GET /metrics`)**: Collects HTTP request counters, latency histograms, and domain metrics (`http_requests_total`, `http_request_duration_seconds`, and custom metrics) scraped every 5 seconds.
* **Grafana Dashboards (`:3001`)**: Auto-provisioned Prometheus datasource for monitoring latency, traffic, errors, and saturation.
* **Health Check (`GET /health`)**: Used by Docker Compose healthchecks to gate dependent containers (`frontend`, `prometheus`).

---

## Quick Demo Access

When `ENV` is not set to `production` (or when `ENABLE_DEMO_SEED=true` is explicitly set in production for hosted demos), the backend seeds demo records automatically:

* **Email**: `demo@tyr.com`
* **Password**: `demo123456`
* **Pre-funded Balances**: `25,000.00 TRY`, `1,500.00 USD`, `1,000.00 EUR`
* **Virtual Cards**: Active virtual Visa card with freeze/unfreeze controls
* **Merchant API Keys**: Override the default seeded keys via `FOODELI_LIVE_API_KEY` and `FOODELI_TEST_API_KEY` (development default live key: `tyr_live_foodeli_secret_key_12345`)

Seeding is disabled by default when `ENV=production` unless `ENABLE_DEMO_SEED=true`.

---

## Tech Stack

| Layer | Technologies |
| :--- | :--- |
| **Backend** | Go 1.26+, Gin-Gonic, `pgx/v5`, `go-redis/v9`, `amqp091-go`, `golang-jwt/jwt/v5`, `gofpdf`, `bcrypt`, AES-256-GCM |
| **Frontend** | React 19, Vite, Tailwind CSS v4, React Router v7, TanStack Query v5, Axios, Lucide React |
| **Data / Messaging** | PostgreSQL 16, Redis 7, RabbitMQ 3 (Management + DLX/DLQ) |
| **Observability** | Prometheus, Grafana |
| **DevOps / CI** | Docker, Docker Compose, GitHub Actions (`go test -v ./...`) |

---

## Port Matrix

| Service | Host Port | Container Port | Access URL |
| :--- | :--- | :--- | :--- |
| **Frontend (Vite / Nginx)** | `3005` | `80` / `3005` | http://localhost:3005 |
| **Backend API (Go Gin)** | `8081` | `8081` | http://localhost:8081 |
| **PostgreSQL** | `55432` | `5432` | `localhost:55432` |
| **Redis** | `56379` | `6379` | `localhost:56379` |
| **RabbitMQ (AMQP)** | `5673` | `5672` | `localhost:5673` |
| **RabbitMQ Management** | `15673` | `15672` | http://localhost:15673 |
| **Prometheus** | `9090` | `9090` | http://localhost:9090 |
| **Grafana** | `3001` | `3000` | http://localhost:3001 |

Ports are offset from defaults so Tyr Fintech can run side-by-side with external merchant services (such as Foodeli) on the same host without port collisions. In `docker-compose.yml`, PostgreSQL (`55432`), Redis (`56379`), RabbitMQ (`5673`/`15673`), and Prometheus (`9090`) bind to `127.0.0.1` so internal infrastructure is not exposed publicly.

---

## API Overview

| Group | Method | Endpoint | Auth | Purpose |
| :--- | :--- | :--- | :--- | :--- |
| **System** | `GET` | `/health` | Public | Container liveness check |
| **System** | `GET` | `/metrics` | Public | Prometheus metrics scrape endpoint |
| **Auth** | `POST` | `/api/v1/auth/register` | Public (5 req/min) | Register user account |
| **Auth** | `POST` | `/api/v1/auth/login` | Public (5 req/min) | Authenticate and issue JWT cookie |
| **Auth** | `POST` | `/api/v1/logout` | User JWT | Clear active session |
| **Wallets** | `GET` | `/api/v1/wallets` | User JWT | List user wallets |
| **Wallets** | `POST` | `/api/v1/wallets` | User JWT | Create currency wallet (`TRY`, `USD`, `EUR`) |
| **Wallets** | `GET` | `/api/v1/wallets/verify/:walletID` | User JWT | Verify recipient wallet before transfer |
| **Wallets** | `DELETE` | `/api/v1/wallets/:walletID` | User JWT | Soft-delete wallet |
| **Transfers** | `POST` | `/api/v1/transfer` | User JWT | Idempotent ACID wallet transfer |
| **Transfers** | `GET` | `/api/v1/exchange-rate` | User JWT | Query cached FX conversion rate |
| **Transfers** | `GET` | `/api/v1/transactions/:walletID` | User JWT | List wallet transaction history |
| **Transfers** | `GET` | `/api/v1/transactions/:walletID/export` | User JWT | Export statement (PDF or CSV) |
| **Cards** | `POST` | `/api/v1/cards` | User JWT | Issue encrypted virtual card |
| **Cards** | `GET` | `/api/v1/cards` | User JWT | List user virtual cards |
| **Cards** | `GET` | `/api/v1/cards/:cardID/details` | User JWT | Decrypt and return card details |
| **Cards** | `GET` | `/api/v1/cards/:cardID/transactions` | User JWT | List card spend history |
| **Cards** | `POST` | `/api/v1/cards/:cardID/freeze` | User JWT | Freeze virtual card |
| **Cards** | `POST` | `/api/v1/cards/:cardID/unfreeze` | User JWT | Reactivate virtual card |
| **Cards** | `POST` | `/api/v1/cards/:cardID/process-payment` | User JWT | Process virtual card merchant payment |
| **Cards** | `DELETE` | `/api/v1/cards/:cardID` | User JWT | Close virtual card |
| **Notifications** | `GET` | `/api/v1/notifications/stream` | User JWT | Open SSE real-time notification stream |
| **Gateway** | `POST` | `/api/v1/charges` | Merchant API Key (60 req/min) | Direct B2B card charge with double-entry settlement |
| **Checkout** | `POST` | `/api/v1/checkout/sessions` | Merchant API Key (60 req/min) | Create hosted checkout session |
| **Checkout** | `GET` | `/api/v1/checkout/sessions/:session_id` | Public (100 req/min) | Fetch hosted checkout summary for UI |
| **Checkout** | `POST` | `/api/v1/checkout/sessions/:session_id/pay` | User JWT | Settle checkout session from user wallet |

---

## Project Structure

```text
├── .env.production.example      # Production environment template
├── .github/workflows/ci.yml     # GitHub Actions backend test pipeline
├── Makefile                     # Root developer task runner
├── docker-compose.yml           # Isolated multi-container environment
├── docker/
│   ├── prometheus/              # Prometheus scrape configuration
│   └── grafana/                 # Auto-provisioned Grafana datasources
├── backend/
│   ├── cmd/api/main.go          # Application bootstrap and dependency wiring
│   ├── config/                  # Environment configuration loader
│   ├── internal/
│   │   ├── db/                  # PostgreSQL, Redis, seeders, table guards
│   │   ├── dto/                 # Request/response contracts
│   │   ├── handlers/            # Gin HTTP controllers and router
│   │   ├── metrics/             # Prometheus metric definitions
│   │   ├── middleware/          # CORS, JWT, Merchant API key, rate limiters, metrics
│   │   ├── models/              # Domain structs
│   │   ├── notifications/       # SSE Hub and async email dispatcher
│   │   ├── queue/               # RabbitMQ connection, exchanges, DLX/DLQ setup
│   │   ├── repos/               # PostgreSQL repositories and ACID transactions
│   │   ├── services/            # Business logic, FX cache wrapper, card simulator
│   │   └── worker/              # RabbitMQ consumers (notifications and webhooks)
│   ├── migrations/              # Versioned SQL migrations
│   ├── pkg/                     # AES-256-GCM encryption, JWT, PDF/CSV, utils
│   └── scripts/                 # End-to-end integration test scripts
└── frontend/
    ├── src/
    │   ├── components/          # Wallets, Cards, Transfer, Modals, TopBar, Toasts
    │   ├── context/             # AuthContext
    │   ├── hooks/               # TanStack Query and SSE stream hooks
    │   ├── lib/axios.js         # Configured Axios client
    │   └── pages/               # Login, Dashboard, Checkout
    ├── Dockerfile               # Multi-stage Nginx build
    └── vite.config.js           # Vite dev configuration
```

---

## Getting Started

### 1. Start Infrastructure

```bash
make docker-up
# or: docker compose up -d
```

### 2. Run Locally (Hot Reload)

```bash
# Terminal 1: Backend API (:8081)
make api

# Terminal 2: Frontend SPA (:3005)
make web
```

### 3. Run Full Stack in Docker

```bash
# Core stack (PostgreSQL, Redis, RabbitMQ, Backend, Frontend)
docker compose up -d --build

# Optional: include Prometheus and Grafana monitoring services
docker compose --profile monitoring up -d --build
```

---

## Testing and Verification

### Unit Tests

```bash
# Full backend suite with Go race detector
cd backend && go test -race -v ./...

# Targeted package test runner
make test
```

### End-to-End Integration Suites

```bash
# Direct B2B Payment Gateway (charge success, idempotency replay, 402/400 declines, 401 auth)
make test-gateway

# Hosted Checkout Flow (session creation, UI details, wallet settlement, RabbitMQ webhook)
make test-checkout
```

---

## Production Deployment Checklist

1. Copy `.env.production.example` to `.env` and replace all placeholder credentials (`POSTGRES_PASSWORD`, `RABBITMQ_DEFAULT_PASS`, `GF_SECURITY_ADMIN_PASSWORD`, `JWT_SECRET`, and a 32-character `CARD_ENCRYPTION_KEY`).
2. Set `ENV=production` to enable `gin.ReleaseMode`, strict CORS whitelisting, and `Secure` cookies. Set `ENABLE_DEMO_SEED=true` only for hosted portfolio/recruiter demos; keep it `false` for strict production deployments.
3. Configure `FRONTEND_URL`, `ALLOWED_ORIGINS`, and the build-time `VITE_API_BASE_URL` argument with your exact HTTPS origins before running `docker compose --env-file .env up -d --build`.
4. Set strong merchant keys via `FOODELI_LIVE_API_KEY` / `FOODELI_TEST_API_KEY` and set `WEBHOOK_SECRET` to enable HMAC-SHA256 webhook signatures (`X-TyrFintech-Signature`).
5. Terminate TLS at a reverse proxy (Caddy, Nginx, or Cloudflare) in front of the frontend and API containers, keeping internal infrastructure ports bound to `127.0.0.1`.
6. Replace `MockExchangeService` with a live Forex API provider behind `CachedExchangeService` and connect a licensed Virtual POS / 3DS v2 provider before handling real card data.

---

## License

MIT License. Built for technical demonstration, distributed systems engineering, and portfolio evaluation.
