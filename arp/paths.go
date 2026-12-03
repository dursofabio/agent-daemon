package arp

import "net/url"

// Endpoint paths, relative to the server origin (they include BasePath).
// Every client and server MUST build paths with these helpers.

func esc(id string) string { return url.PathEscape(id) }

const (
	PathPairExchange    = BasePath + "/pair/exchange"
	PathTokensRenew     = BasePath + "/tokens/renew"
	PathTokensRevoke    = BasePath + "/tokens/revoke"
	PathDaemonsRegister = BasePath + "/daemons/register"
)

func PathHeartbeat(daemonID string) string {
	return BasePath + "/daemons/" + esc(daemonID) + "/heartbeat"
}

func PathRecoverOrphans(daemonID string) string {
	return BasePath + "/daemons/" + esc(daemonID) + "/recover-orphans"
}

func PathDeregister(daemonID string) string {
	return BasePath + "/daemons/" + esc(daemonID) + "/deregister"
}

func PathClaim(daemonID string) string {
	return BasePath + "/daemons/" + esc(daemonID) + "/claim"
}

func PathWake(daemonID string) string {
	return BasePath + "/daemons/" + esc(daemonID) + "/wake"
}

func PathPrepareLease(runID string) string {
	return BasePath + "/runs/" + esc(runID) + "/prepare-lease"
}
func PathStart(runID string) string     { return BasePath + "/runs/" + esc(runID) + "/start" }
func PathStatus(runID string) string    { return BasePath + "/runs/" + esc(runID) + "/status" }
func PathEvents(runID string) string    { return BasePath + "/runs/" + esc(runID) + "/events" }
func PathUsage(runID string) string     { return BasePath + "/runs/" + esc(runID) + "/usage" }
func PathSession(runID string) string   { return BasePath + "/runs/" + esc(runID) + "/session" }
func PathComplete(runID string) string  { return BasePath + "/runs/" + esc(runID) + "/complete" }
func PathFail(runID string) string      { return BasePath + "/runs/" + esc(runID) + "/fail" }
func PathCancelAck(runID string) string { return BasePath + "/runs/" + esc(runID) + "/cancel-ack" }
func PathSelf(runID string) string      { return BasePath + "/runs/" + esc(runID) + "/self" }

func PathSkill(sha256 string) string { return BasePath + "/skills/" + esc(sha256) }
