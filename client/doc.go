// Package client is the daemon side of the Agent Run Protocol v1
// (docs/protocol-spec/README.md). It speaks HTTP to any ARP server and
// contains no agent supervision logic.
//
// Guarantees:
//
//   - Every request carries ARP-Client and ARP-Capabilities, plus
//     "Authorization: Bearer <device token>" except for /pair/exchange.
//     Paths are always built with the helpers of package arp.
//   - Failures are *Error values. RFC 9457 problem documents are decoded;
//     non-JSON error bodies (an HTML 502 from a proxy) are tolerated and
//     classified by status. KindOf maps them to the actions of README §3;
//     Retry implements backoff with ±20% jitter honoring Retry-After.
//   - Destructive actions need an ARP answer: only a 404 with code
//     not_found stops an agent, makes the daemon re-register or counts as
//     an outbox rejection, and only a 401 token_invalid/token_expired
//     triggers OnUnauthorized. A bare 404 or 401 (a proxy, a misrouted
//     request, a deploy window) is transient.
//   - PollActionOf turns the status poll into continue, cancel (then
//     cancel-ack) or stop (terminal status or 404 not_found: no cancel-ack).
//   - Terminal reports go through a durable Outbox (one 0600 file per run,
//     temp file + fsync + rename + directory fsync; a temp file left by a
//     crash is adopted, never silently deleted). Already-terminal answers
//     with the status the report sets count as delivered, with another
//     status as superseded (dropped, warned); stale_dispatch drops the
//     report silently, and an undelivered success is never turned into a
//     failure.
//   - RenewToken never switches token: v1 does not rotate on renew.
//   - Two consecutive network failures of Heartbeat close the idle
//     keep-alive connections, so a dead pooled socket is not reused.
//   - FetchSkill downloads skill bundles without a total deadline but with
//     an idle watchdog; retryable failures match ErrTransient.
//   - Recover enforces the startup order of README §6.1: outbox replay,
//     then recover-orphans with the still pending run ids, once per Client.
//   - EventBatcher assigns seq and observation times, bounds batches
//     (500 events, 1 MiB), truncates content/output to 64 KiB on a UTF-8
//     boundary and redacts secrets before anything leaves the machine.
//     It is lossy by design and never decides the outcome of a run.
//   - RunWake keeps the optional wake channel (SSE preferred, else
//     WebSocket) alive with a silence watchdog and 1→30 s reconnection
//     backoff. It only signals: claims always go through HTTP.
//
// Timings come from the server config (arp.Config) and every interval can
// be overridden in the options, so tests run with millisecond values; the
// clock, the jitter source and the timer used for waits are injectable.
package client
