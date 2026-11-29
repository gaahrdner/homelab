# Cloudflared - Cloudflare Tunnel

Exposes internal Kubernetes services to the public internet via Cloudflare Tunnel.

## Overview

Cloudflared creates secure outbound-only connections to Cloudflare's edge network, allowing you to expose services without opening firewall ports. Traffic flows:

```
Internet → Cloudflare Edge → Tunnel → cloudflared pods → Kubernetes Service
```

**Architecture**: Locally-managed tunnel (configuration in Git, not dashboard-managed)

## Current Tunnel Hostnames

### texasdust.org
- **Tunnel ID**: af22f227-24f2-4520-8f39-90e0cc3403a9
- **Backend**: `wordpress.texasdust:80` (WordPress nonprofit site)
- **Replicas**: 2 (for high availability)

### keeper.alderwood.house
- **Tunnel ID**: af22f227-24f2-4520-8f39-90e0cc3403a9
- **Backend**: `keeper.keeper:3000` (Keeper calendar sync service)
- **Purpose**: Public HTTPS origin for Google OAuth callbacks

### llm.alderwood.house (Dedicated LiteLLM Tunnel + Workers VPC)
- **Tunnel ID**: `142408b9-49af-44ed-aa49-70460ca548cf`
- **Deployment**: `cloudflared-litellm` (2 replicas)
- **Credentials**: 1Password item `cloudflare-tunnel-litellm` (`mbn7rk3d5gfgofrv3a2zt2tdoe`)
- **Exposed Paths**: `^/(v1/|mcp/)` only (`/ui`, `/key/*`, etc. return `404`)
- **Backend**: `litellm.litellm.svc.cluster.local:4000` (also registered as Workers VPC Service `01a22931-19ad-7ed2-8f3d-dea473d64d6c`)
- **Auth**: Scoped LiteLLM virtual key (`models: ["auto_router"]`) stored in 1Password (`litellm-cloudflare-workers-key`), optionally gated by a Cloudflare Access Service Token on `llm.alderwood.house`

## Configuration

**Tunnel Credentials**: Stored in 1Password
- Vault: kubernetes (mbn7rk3d5gfgofrv3a2zt2tdoe)
- Item: cloudflare-tunnel-texasdust-org
- Key: token (contains credentials JSON)

**Ingress Rules**: Defined in ConfigMap
- Routes hostnames to internal Kubernetes services
- Uses service DNS names (e.g., `wordpress.texasdust:80`)
- Catch-all returns 404 for unknown hosts

**DNS Routing**: Cloudflare DNS CNAME
- Record: `texasdust.org` → `af22f227-24f2-4520-8f39-90e0cc3403a9.cfargotunnel.com`
- Record: `keeper.alderwood.house` → `af22f227-24f2-4520-8f39-90e0cc3403a9.cfargotunnel.com`
- Proxy: Enabled (orange cloud)

## Monitoring

- **Metrics Port**: 2000
- **ServiceMonitor**: Enabled for Prometheus scraping
- **Health Check**: `/ready` endpoint on port 2000

## Verification

Check tunnel status:
```bash
# Check pods
kubectl get pods -n cloudflared

# Check logs
kubectl logs -n cloudflared -l app=cloudflared

# Check Cloudflare dashboard
# Zero Trust → Networks → Tunnels
# Should show tunnel as "Healthy" with 2 connections
```

## Dependencies

- 1Password Connect (for credentials sync)
- Cloudflare DNS CNAME record pointing to tunnel
- Target service must exist and be accessible via cluster DNS

## Notes

- Cloudflared connects OUTBOUND to Cloudflare (no ingress needed)
- LoadBalancer/HTTPRoute on the service are independent and can coexist
- Multiple replicas provide HA but don't load balance (per Cloudflare design)
- Tunnel credentials are scoped to the specific tunnel
