// Package conformance holds the end-to-end conformance tests between the
// daemon-side ARP client (package client) and the in-memory fake ARP server
// (package fakeboard). Both were written from docs/protocol-spec/README.md;
// these tests drive the real client against the real fake over HTTP to catch
// places where the two readings of the spec diverge. It contains no
// production code.
package conformance
