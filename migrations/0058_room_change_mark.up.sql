-- A direct or group room's change mark (#325; train:sync-fanout direction of 2026-12-29: every change that alters a
-- room's synthesized state leaves a change mark in its own transaction): the last transaction that changed what a sync
-- shows of the room without a message row. A classic sync reads again only the rooms with a row or a mark its position
-- does not show.
ALTER TABLE room ADD COLUMN change_tx xid8;
