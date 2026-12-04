package api

import "github.com/muxlio/muxlio-core/internal/subsystemhealth"

// SubsystemHealthProvider supplies live subsystem readiness readings.
// The coordinator implementation is *subsystemhealth.Tracker; tests may stub it.
type SubsystemHealthProvider interface {
	All() []subsystemhealth.SubsystemReading
}

// StorageUnavailableError reports that durable admission is currently fenced.
type StorageUnavailableError struct{}

func (StorageUnavailableError) Error() string { return "coordinator storage is unavailable" }

func (e StorageUnavailableError) ProtocolError() (int, string, string) {
	return 503, CodeStoreError, e.Error()
}
