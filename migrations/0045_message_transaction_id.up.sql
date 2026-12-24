-- A Matrix write keeps its client transaction ID, so sync and the timeline routes can return it in
-- unsigned.transaction_id to the device that sent it (ClientEvent.unsigned.transaction_id). The retry key names the
-- device, so no device is stored. A nullable column without a default changes only the catalog.
ALTER TABLE public.message ADD COLUMN transaction_id text;
