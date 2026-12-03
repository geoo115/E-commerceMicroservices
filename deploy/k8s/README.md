# Kubernetes & GitOps Deployment (Kustomize)

Production-oriented Kubernetes manifests for deploying all 8 services of **E-commerceMicroservices** with Kustomize and ArgoCD.

## Layout

```text
deploy/k8s/
├── base/                    # Deployments, Headless gRPC Services, HPA, Ingress, ConfigMap/Secret template
├── overlays/prod/           # Environment image tags & Kustomize overlay (tracked by ArgoCD)
└── migrations/              # Versioned batch/v1 SQL migration Job (CREATE INDEX CONCURRENTLY)
```

## Production Highlights

- **gRPC L7 Load Balancing:** Core internal gRPC services (`product-service`, `inventory-service`, `order-service`, `auth-service`, `cart-service`, `payment-service`, `review-service`) use **Headless Services** (`clusterIP: None`) paired with client-side `dns:///` + `round_robin` + `MaxConnectionAge: 30s` to avoid HTTP/2 connection pinning across replicas.
- **Distroless Non-Root Security:** Every container runs as numeric UID/GID `65532` (`gcr.io/distroless/static-debian12:nonroot`) with `readOnlyRootFilesystem` and dropped Linux capabilities.
- **Autoscaling & Resource Hygiene:** `HorizontalPodAutoscaler` (`api-gateway-hpa`) + explicit memory limits (`GOMEMLIMIT`) without artificial tight CPU throttles.
- **Zero-Downtime Migrations:** `migrations/order-db-migrate-job.yaml` runs `CREATE INDEX CONCURRENTLY` inside a `batch/v1 Job` with a `schema_migrations` ledger table.

## Usage

```bash
# Preview rendered manifests
kubectl kustomize deploy/k8s/overlays/prod

# Apply to a cluster (after creating namespace & replacing secret placeholders)
kubectl create namespace ecommerce --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -k deploy/k8s/overlays/prod

# Run SQL migration Job
kubectl apply -f deploy/k8s/migrations/order-db-migrate-job.yaml
```

> **Note:** `base/config.yaml` includes an example `Secret` for local/lab clusters (`kind`, `k3d`, `minikube`). In real production clusters, manage secrets via **ExternalSecrets** or **SealedSecrets**.
