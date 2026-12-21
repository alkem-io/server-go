CREATE INDEX idx_audit_entry_correlation ON audit_entry(correlation_id) WHERE correlation_id IS NOT NULL;
