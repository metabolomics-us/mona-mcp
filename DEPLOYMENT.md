# mona-mcp Deployment Guide

## Architecture

mona-mcp is a standalone MCP server providing read-only access to the MassBank of North America (MoNA) spectral library. It wraps the public REST API at `mona.fiehnlab.ucdavis.edu` and is completely independent from the mona backend (no shared code, infrastructure, or URL base).

**Deployment target:** `mona.mcp.metabolomics.us`  
**Host:** whiteale.fiehnlab.ucdavis.edu (standard SLURM job server)  
**CI:** ci.metabolomics.us (Woodpecker)  
**Infrastructure:** SLURM job + nginx reverse proxy + Let's Encrypt TLS  
**Port:** 8080 (internal), 443 (external via nginx)

## Prerequisites

1. **DNS record** for `mona.mcp.metabolomics.us` pointing to whiteale.fiehnlab.ucdavis.edu
2. **Let's Encrypt certificate** for `mona.mcp.metabolomics.us` (via certbot DNS-01)
3. **nginx** configured on whiteale with reverse proxy
4. **SLURM** access on whiteale for job submission

### ⚠️ deploy.sh must run ON THE HOST, not from a Mac

The `deploy/whiteale/deploy.sh` script **must be executed directly on whiteale** (an x86_64 host). It will **not work from a Mac** or any ARM64 machine.

**Why:** `preflight()` reads the local `uname -m` and refuses anything other than `x86_64`/`amd64` (deploy/whiteale/deploy.sh:78). This is intentional: the script builds a native Docker image matching the host architecture. whiteale is x86_64, so the check fails on a Mac.

Note this checks the **local** machine even when you intend to deploy remotely — the script has no remote mode. That is what makes it host-only.

**If you try to run it from a Mac**, you'll see:
```
ERROR: host is arm64, expected x86_64/amd64; this script builds a native image
```

**Correct usage** — the script is not installed at a fixed host path. Run it from a checkout on the host:

```bash
# SSH to whiteale first
ssh wohlgemuth@whiteale.fiehnlab.ucdavis.edu

# From a checkout on the host:
cd ~/mona-mcp && ./deploy/whiteale/deploy.sh            # full deploy
cd ~/mona-mcp && ./deploy/whiteale/deploy.sh --verify   # verify only, changes nothing
cd ~/mona-mcp && ./deploy/whiteale/deploy.sh --build    # build only, no restart
cd ~/mona-mcp && ./deploy/whiteale/deploy.sh --rollback # restore previous image
```

`/opt/mona-mcp/` holds only `docker-compose.yml`; there is no `deploy.sh` there.

**Modes:** deploy mode takes no argument — invoke it bare (`deploy.sh`) or with `--deploy`; both are accepted (`""|--deploy` in `main()`). The other valid flags are `--build`, `--verify`, `--rollback`; anything else dies with `unknown argument`.

**Rollback:** every deploy re-tags the image that was serving immediately before it as `mona-mcp:prev`, so `--rollback` restores exactly one generation back.

## Deployment Steps

### 1. Build the binary

```bash
cd mona-mcp-dev
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o mona-mcp ./cmd/mona-mcp
```

### 2. Deploy to whiteale

```bash
# Copy binary to server (coordinate with fiehnlab ops team)
scp mona-mcp <ops-user>@whiteale.fiehnlab.ucdavis.edu:/opt/mona-mcp/mona-mcp

# Or use Woodpecker CI to build and deploy automatically
# (requires deploy secret configuration in Woodpecker)
```

### 3. Configure nginx vhost

Create `/etc/nginx/conf.d/mona-mcp.conf` on whiteale:

```nginx
server {
    listen 443 ssl http2;
    server_name mona.mcp.metabolomics.us;

    ssl_certificate /etc/letsencrypt/live/mona.mcp.metabolomics.us/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/mona.mcp.metabolomics.us/privkey.pem;

    ssl_protocols TLSv1.2 TLSv1.3;
    ssl_ciphers HIGH:!aNULL:!MD5;
    ssl_prefer_server_ciphers on;

    location /mcp {
        proxy_pass http://127.0.0.1:8080/mcp;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        
        proxy_http_version 1.1;
        proxy_set_header Connection "";
        proxy_buffering off;
        proxy_cache off;
    }

    location /healthz {
        proxy_pass http://127.0.0.1:8080/healthz;
        proxy_set_header Host $host;
    }

    location / {
        return 301 https://mona.mcp.metabolomics.us$request_uri;
    }
}

server {
    listen 80;
    server_name mona.mcp.metabolomics.us;
    return 301 https://$server_name$request_uri;
}
```

Test and reload nginx:
```bash
sudo nginx -t
sudo systemctl reload nginx
```

### 4. Request TLS certificate

```bash
sudo certbot certonly --manual --preferred-challenges dns -d mona.mcp.metabolomics.us
```

Add the TXT record `_acme-challenge.mona.mcp.metabolomics.us` to DNS, then complete the challenge.

### 5. Submit SLURM job

```bash
# Submit the job
sbatch /opt/mona-mcp/mona-mcp.slurm

# Check job status
squeue -u $USER

# View logs
tail -f /var/log/mona-mcp/slurm-*.out
```

The SLURM job script is in `deploy/mona-mcp.slurm`. It runs the mona-mcp binary as a long-running service (30-day max walltime).

### 6. Verify deployment

```bash
# Check health endpoint
curl https://mona.mcp.metabolomics.us/healthz

# Test MCP endpoint
curl -X POST https://mona.mcp.metabolomics.us/mcp \
  -H "Content-Type: application/json" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
```

### 7. Add to portal probes

Update `/etc/mcp-portal-probes.json` on the portal server:

```json
{
  "servers": [
    {"id": "mona", "url": "https://mona.mcp.metabolomics.us/healthz"}
  ]
}
```

### 8. Register in wcmc-mcp manifest

Add to `wcmc-mcp/manifest.yaml`:

```yaml
- id: mona
  name: MoNA
  description: MassBank of North America spectral library search
  url: https://mona.mcp.metabolomics.us/mcp
  auth: none
  tools:
    - mona_search_spectra
    - mona_get_spectrum
    - mona_search_count
    - mona_list_spectra
    - mona_service_info
```

## Environment Variables

- `PORT` - HTTP port (default: 8080)
- `VERSION` - Version string (default: 1.0.0)

## Monitoring

- **Logs:** `/var/log/mona-mcp/slurm-*.out` and `.err`
- **Health:** `https://mona.mcp.metabolomics.us/healthz`
- **Rate limiting:** 50 req/min per IP (token bucket, burst 20)
- **SLURM status:** `squeue -u $USER`

## Troubleshooting

**Service won't start:**
- Check SLURM job status: `squeue -u $USER`
- Check logs: `tail -f /var/log/mona-mcp/slurm-*.out`
- Verify binary exists: `ls -lh /opt/mona-mcp/mona-mcp`

**TLS errors:**
- Verify cert exists: `sudo certbot certificates`
- Check nginx config: `sudo nginx -t`

**Rate limit exceeded:**
- Default: 50 req/min per IP
- Adjust in `cmd/mona-mcp/main.go` (rateLimiter initialization)

**SLURM job fails:**
- Check partition availability: `sinfo -p production`
- Verify resource limits: `scontrol show config`
- Check error log: `tail -f /var/log/mona-mcp/slurm-*.err`

## Rollback

```bash
# Stop SLURM job
scid <job-id>

# Restore previous binary
sudo cp /opt/mona-mcp/mona-mcp.backup /opt/mona-mcp/mona-mcp

# Resubmit job
sbatch /opt/mona-mcp/mona-mcp.slurm
```

## Coordination with fiehnlab ops

This deployment requires coordination with the fiehnlab team:
1. DNS record for `mona.mcp.metabolomics.us`
2. TLS certificate via Let's Encrypt
3. nginx vhost configuration on whiteale
4. SLURM job submission privileges
5. Binary deployment to `/opt/mona-mcp/`

Contact: fiehnlab ops team (internal)