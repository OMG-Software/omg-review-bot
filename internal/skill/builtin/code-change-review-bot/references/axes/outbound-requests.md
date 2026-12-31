# Axis: Outbound Requests

Load when the change makes HTTP, gRPC, DNS, SMTP or other network calls, especially to a host that input or configuration chooses: fetching a URL, calling a third-party API, sending a webhook, following redirects. Use with `review-angles.md`. `axes/load-and-shutdown.md` covers retries and pools in services, and `axes/cryptography.md` covers TLS.

- **Server-side request forgery.** Where input influences the URL, host or port:
  - Allow only listed schemes and hosts.
  - Refuse private, loopback, link-local and metadata addresses (`10/8`, `172.16/12`, `192.168/16`, `127/8`, `169.254.169.254`, `::1`, `fc00::/7`, `fe80::/10`, `::ffff:127.0.0.1`), in every spelling (decimal, octal, short forms).
  - Resolve the name once, check the address, and connect to that same address, so DNS rebinding can't swap it.
  - Check again on every redirect, or turn redirects off.
  - Use the project's egress proxy where it has one.
- **Timeouts.** Set a connect, read and overall deadline on every call. Many clients default to none: Python `requests`, and Go's `http.Client` with a zero `Timeout`.
- **Retries.** Retry only idempotent operations, or ones with an idempotency key. Keep retries bounded, with exponential backoff and jitter, and honour `Retry-After`. A retry loop that multiplies load on a failing dependency makes the outage worse.
- **Responses.** Read the body with a size cap, and check the status and content type before using it. Validate it against the shape you expect, and limit decompression. Never let a response from another system decide an authorization.
- **Credentials.**
  - Don't forward credentials across a redirect to another host.
  - Don't put secrets in URLs or query strings, where logs and proxies keep them.
  - Give each destination its own credential, with the narrowest scope.
- **Outbound webhooks.**
  - Sign each payload with a per-subscriber key, and include a timestamp so receivers can refuse replays.
  - Apply the request-forgery rules to subscriber URLs.
  - Deliver off the request path, with retries and a dead-letter queue.
  - Delivery is at least once, so say so to receivers.
- **When the dependency fails.** The caller must survive the other system being slow, down or wrong: fall back, degrade or fail fast, and never hang a request thread. Don't pass upstream error bodies on to users raw.
- **Limits and cost.** Respect the third party's rate limits and quotas. Watch for paid calls made per request (`axes/cloud-cost.md`).
- **Logging.** Don't log full request or response bodies that hold secrets or personal data.
