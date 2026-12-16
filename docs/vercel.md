# Vercel + Upstash Redis

Vercel runs api/index.go as a Go Function. Local and Docker runs use main.go and keep their file-based configuration.

## Production variables

- APIKEY authenticates API requests and the dashboard. Use a random 32-byte value encoded as hex.
- DASHBOARD_ENCRYPTION_KEY must contain 64 hexadecimal characters. Back it up securely. Changing it without migrating the Redis value will prevent access to saved accounts.
- UPSTASH_REDIS_REST_URL and UPSTASH_REDIS_REST_TOKEN come from Connect → REST in Upstash. Use the read/write token.

Keep secrets out of Git. The local .env.vercel file contains the first two keys. Set the variables for Production and redeploy after changes. Use separate Redis databases for different environments.

## Deployment and checks

Link the Vercel project with the CLI. Deploy with vercel deploy --prod from the repository root using .vercelignore. Keep accounts.json, cookie files, logs and .env files excluded.

Open /health to check the process. Open /keys in a trusted browser and enter APIKEY when prompted. The browser saves this key in local storage. Add accounts through the dashboard. Local accounts are not imported. Send the same key as a Bearer token for /v1/models and /v1/chat/completions.

The dashboard stores encrypted account cookies and settings at claude2api:dashboard:v1 using AES-256-GCM. Concurrent changes may return HTTP 409. Reload before retrying. HTTP 503 can indicate missing credentials, Redis failure or an incorrect encryption key.

The serverless deployment disables the browser gateway and Mirror API. Model discovery runs on demand when listing models. Recent requests, account locks and cooldowns are per instance. Long streams may end at the configured 300-second timeout.
