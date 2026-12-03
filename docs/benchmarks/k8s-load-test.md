# Kubernetes Production Benchmarks & Engineering Case Study

This document records the measured performance, reliability, observability, and database scaling benchmarks executed on the **E-commerceMicroservices** platform running on a 4-node Kubernetes cluster (`1 control-plane + 3 worker nodes`, CloudNativePG PostgreSQL 16 HA, Redis 7, Apache Kafka 3.9 KRaft, NGINX Ingress, Prometheus/Grafana/Loki/Tempo, and ArgoCD).

---

## 1. End-to-End Load Test Progression (`k6`, 60 VUs, 35s Mixed Workload)

Workload mix: **70%** `GET /api/v1/products/{id}` (Redis cache + gRPC composition), **20%** `GET /api/v1/products` (catalog listing via Postgres), **10%** `POST /api/v1/orders` (JWT auth + Postgres TX + Transactional Outbox + Kafka + Inventory reservation).

| Metric | Baseline (Initial Deploy) | Step 1: Fix `inventory-service` CPU Throttling | Step 2: Fix K8s gRPC Load Balancing (`Headless` + `round_robin` + `MaxConnectionAge`) | Total Improvement |
|---|---|---|---|---|
| **Throughput (RPS)** | `3,772 req/s` (`132,033` reqs) | `4,035 req/s` (`141,223` reqs) | **`12,204 req/s`** (`427,146` reqs; peak `~18,200 req/s`) | **+223% (3.2×)** |
| **p50 Latency** | `1.86 ms` | `1.79 ms` | **`1.50 ms`** | **−19%** |
| **p95 Latency** | `66.67 ms` | `57.68 ms` | **`8.50 ms`** | **−87%** |
| **p99 Latency** | `86.84 ms` | `70.58 ms` | **`28.90 ms`** | **−67%** |
| **HTTP Error Rate** | `0.00%` | `0.00%` | **`0.00%`** (`0 / 427,146`) | **Zero errors** |
| **Kafka DLQ Messages** | `0` | `0` | **`0`** | **Zero data loss** |

### Root Causes Diagnosed & Resolved

1. **CPU Throttling (Linux CFS Quota):** `inventory-service` hit `500m / 500m` (`100%`) of its CPU limit on 1 replica under mixed load. Scaling declaratively to 2 replicas and removing the tight `limits.cpu` (while keeping `limits.memory: 256Mi` + `GOMEMLIMIT=220MiB`) reduced p99 by **19%** immediately.
2. **Kubernetes gRPC (HTTP/2) L4 Load-Balancing Trap:** Under standard `ClusterIP`, persistent HTTP/2 connections pinned **85%** of `product-service` CPU (`416m` vs `70m`) onto a single replica.
   - **Fix:** Switched core gRPC services to Headless Services (`clusterIP: None`), enabled `dns:///` + `round_robin` in [`pkg/grpcx/client.go`](../../pkg/grpcx/client.go), and added `MaxConnectionAge: 30s` (`Grace: 5s`) in [`pkg/grpcx/server.go`](../../pkg/grpcx/server.go) so clients periodically re-resolve DNS and discover new HPA pods.
   - **Prometheus Proof (`grpc_server_handled_total` per Pod):**
     - `product-service`: **`213,566` vs `213,582` RPCs** (`50.00% / 50.00%`, delta `0.003%`)
     - `inventory-service`: **`149,701` vs `149,707` RPCs** (`50.00% / 50.00%`)
     - `order-service`: **`21,289` vs `21,291` RPCs** (`50.00% / 50.00%`)

---

## 2. Go Runtime Profiling (`pprof` on Internal `:9100`) & Hot-Path Optimization

- Exposed `/debug/pprof/*` internally on `:9100` in [`pkg/metrics/metrics.go`](../../pkg/metrics/metrics.go) (verified `HTTP 404` on public Ingress `:8080`).
- Captured 15s CPU & Heap profiles from `product-service` under `k6` load **before** and **after** replacing GORM's 3-query `ListProducts` (`Count` + `Find` + `Preload`) with a single raw SQL `LEFT JOIN` + `COUNT(*) OVER()`, Redis Protobuf caching, and `golang.org/x/sync/singleflight` (anti-cache-stampede) in [`product-service/internal/product/service.go`](../../product-service/internal/product/service.go):

| `pprof` Metric (15s CPU Profile on `product-service`) | Before Optimization | After Optimization | Improvement |
|---|---|---|---|
| **Total CPU Samples (15s)** | `23.79 s` (`158.6%`) | **`14.08 s`** (`93.9%`) | **−40.8% total CPU** |
| **`(*Service).ListProducts` CPU** | `6.61 s` (`27.78%`) | **`0.48 s`** (`3.41%`) | **13.8× less CPU (−92.7%)** |
| **`gorm.(*DB).Count` CPU** | `1.64 s` (`6.89%`) | **`0.00 s`** (`0%`) | **Eliminated** |
| **`gorm.(*DB).Find` CPU** | `4.70 s` (`19.76%`) | **`1.25 s`** (`8.88%`, `BatchGetProducts` only) | **−73.4%** |

- **Tracing Insight:** With OpenTelemetry `AlwaysSample()` enabled across all 8 services, `pprof` heap profiling (`alloc_space`) also surfaced ~`257 MB / 15s` in OTel span/attribute allocations — confirming why production high-RPS fleets pair head-based sampling (1%–5%) with 100% error sampling.

---

## 3. PostgreSQL 16 HA & 10-Million-Row Scaling Benchmarks

Measured on CloudNativePG (`pg-ecommerce`: 1 Primary + 1 Streaming Read Replica on NVMe storage).

| Benchmark Scenario (10,000,000 Rows, `906 MB`) | Before | After | Speedup |
|---|---|---|---|
| **User Orders Query (`WHERE user_id = 42 AND created_at >= now() - 30d`)** | Parallel Seq Scan: **`118.16 ms`** (`88,570` buffers) | `CREATE INDEX CONCURRENTLY ... INCLUDE`: **`0.046 ms`** (`13` buffers) | **2,568× faster** |
| **Deep Pagination (`OFFSET 2,000,000` vs Keyset `WHERE id < 8,000,000`)** | `OFFSET`: **`172.68 ms`** (`28,633` buffers) | Keyset Cursor: **`0.031 ms`** (`7` buffers) | **5,570× faster** |
| **Monthly Declarative Partitioning (3M rows, 6 partitions)** | Full scan | Partition Pruning (1 of 6 partitions): **`0.043 ms`** (`9` buffers) | **5 of 6 partitions skipped** |
| **Streaming Read Replica (`pg-ecommerce-ro`)** | — | `pg_is_in_recovery() = true`, **`10,000,000`** rows replicated | **Real-time WAL sync** |

---

## 4. High Availability, Security & Operations Verification

- **Chaos Failover (PostgreSQL Primary Kill):** Force-deleted Primary pod (`kubectl delete pod --force --grace-period=0`). CloudNativePG promoted the Replica and switched `pg-ecommerce-rw` automatically in **3 seconds** (`RTO = 3s`, `RPO = 0`), with API immediately returning `HTTP 200`.
- **Multi-Replica Shared Rate Limiting:** Upgraded [`api-gateway/internal/middleware/ratelimit.go`](../../api-gateway/internal/middleware/ratelimit.go) to an atomic Redis Lua script (`INCR` + `EXPIRE`). Verified across multiple replicas: 25 auth requests → **20 allowed, 5 rejected with `HTTP 429`**.
- **Distributed Idempotency (`Idempotency-Key`):** Added [`api-gateway/internal/middleware/idempotency.go`](../../api-gateway/internal/middleware/idempotency.go) backed by Redis `SET NX` in-flight locking + 24h response caching on `POST /api/v1/orders` and `POST /api/v1/orders/:id/payment`. Verified live: 3 retries with the same `Idempotency-Key` created **1 order** and returned `Idempotency-Replayed: true` on attempts 2 & 3 (while `5xx` releases the lock for safe retries).
- **Gateway Circuit Breaker:** Added 3-state (`Closed → Open → Half-Open` single-probe) [`api-gateway/internal/middleware/circuitbreaker.go`](../../api-gateway/internal/middleware/circuitbreaker.go) exporting Prometheus gauge `gateway_circuit_breaker_state` with `503` fail-fast (`X-Circuit-Breaker: open`).
- **Versioned SQL Migration Job:** Executed `batch/v1 Job` (`order-db-migrate-v1`) creating `schema_migrations` and `CREATE INDEX CONCURRENTLY` (`1/1 Complete` in 6s).
- **Full LGTM Observability:** Prometheus (`ServiceMonitor`/`PodMonitor`), Grafana dashboards, Loki + Promtail centralized JSON `slog` logs, OpenTelemetry + Grafana Tempo distributed tracing with `trace_id` log correlation, and SLO `PrometheusRule` alerts.
- **GitOps Delivery:** Deployed ArgoCD (`Synced / Healthy`, `selfHeal: true`) tracking Kustomize `overlays/prod`.
