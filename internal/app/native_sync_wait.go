package app

// SyncWakes is a source of notifications that prompt a fresh sync read.
type SyncWakes interface {
	Subscribe() (wake <-chan struct{}, cancel func())
}
