# mona-mcp Deployment Guide

## Architecture

mona-mcp is a standalone MCP server providing read-only access to the MassBank of North America (MoNA) spectral library. It wraps the public REST API at `mona.fiehnlab.ucdavis.edu` and is completely independent from the mona backend (no shared code, infrastructure, or URL base).

**Deployment target:** `mona.mcp.metabolomics.us`  
**Infrastructure:** kvm-node-12 (128.120.143.172), nginx vhost, Let's Encrypt TLS, ECS task (future)  
**Port:** 8080 (internal), 443 (external via nginx)

## Prerequisites

1. **DNS record** for `mona.mcp.metabolomics.us` pointing to 128.120.143.172
2. **Let's Encrypt certificate** for `mona.mcp.metabolomics.us` (via certbot DNS-01)
3. **nginx** configured on kvm-node-12
4. **Docker** (for ECS deployment, if using containers)

## Deployment Steps

### 1. Build the binary

```bash
cd mona-mcp-dev
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o mona-mcp ./cmd/mona-mcp
```

### 2. Deploy to kvm-node-12

```bash
# Copy binary to server
scp mona-mcp woodpecker-ci@kvm-node-12:/opt/mona-mcp/mona-mcp

# Or use Docker
docker build -t mona-mcp:latest .
docker tag mona-mcp:latest <ecr-registry>/mona-mcp:latest
docker push <ecr-registry>/mona-mcp:latest
```

### 3. Configure nginx vhost

Create `/etc/nginx/conf.d/mona-mcp.conf`:

```nginx
server {
    listen 443 ssl http2;
    server_name mona.mcp.metabolomics.us;

    ssl_certificate /etc/letsencrypt/live/mona.mcp.metabolomics.us/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/mona.mcp.metabolomics.us/privkey.pem;

    location /mcp {
        proxy_pass http://127.0.0.1:8080/mcp;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
    }

    location /healthz {
        proxy_pass http://127.0.0.1:8080/healthz;
        proxy_set_header Host $host;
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

### 5. Start the service

**Direct binary:**
```bash
sudo /opt/mona-mcp/mona-mcp &
```

**Docker:**
```bash
docker run -d --name mona-mcp -p 8080:8080 mona-mcp:latest
```

**Systemd service** (create `/etc/systemd/system/mona-mcp.service`):
```ini
[Unit]
Description=mona-mcp MCP server
After=network.target

[Service]
Type=simple
User=mona-mcp
WorkingDirectory=/opt/mona-mcp
ExecStart=/opt/mona-mcp/mona-mcp
Restart=on-failure
Environment=PORT=8080

[Install]
WantedBy=multi-user.target
```

Enable and start:
```bash
sudo systemctl daemon-reload
sudo systemctl enable mona-mcp
sudo systemctl start mona-mcp
```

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

Update `/etc/mcp-portal-probes.json` on kvm-node-12:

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

- **Logs:** `/var/log/mona-mcp.log` (if using systemd) or Docker logs
- **Health:** `https://mona.mcp.metabolomics.us/healthz`
- **Rate limiting:** 50 req/min per IP (token bucket, burst 20)

## Troubleshooting

**Service won't start:**
- Check port 8080 is not in use: `lsof -i :8080`
- Check logs: `journalctl -u mona-mcp -f` or `docker logs mona-mcp`

**TLS errors:**
- Verify cert exists: `sudo certbot certificates`
- Check nginx config: `sudo nginx -t`

**Rate limit exceeded:**
- Default: 50 req/min per IP
- Adjust in `cmd/mona-mcp/main.go` (rateLimiter initialization)

## Rollback

```bash
# Stop service
sudo systemctl stop mona-mcp

# Restore previous binary
sudo cp /opt/mona-mcp/mona-mcp.backup /opt/mona-mcp/mona-mcp

# Start service
sudo systemctl start mona-mcp
```