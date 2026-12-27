//go:build dev

package nats

// onlyConfigured: development builds never connect to the servers that a
// server announces, only to the ones of the connection (checked by
// internal/safety).
const onlyConfigured = true
