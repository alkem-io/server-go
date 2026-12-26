-- Deleting any entity sets membership_request.decided_by to NULL where it names that entity (ON DELETE SET NULL). Without
-- an index on the column every deletion read the whole table, so the offer clean-up's cost grew with every request in the
-- database (server-go#329). The index holds only decided requests.
CREATE INDEX idx_membership_request_decided_by ON public.membership_request(decided_by) WHERE decided_by IS NOT NULL;
