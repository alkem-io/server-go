-- alkem-io/server-go#237: the Matrix thread list pages a room's thread roots by their newest reply. It walks the room's
-- thread replies newest first in this index and stops at the page, so the room's other messages are never read.
CREATE INDEX idx_message_thread_reply ON public.message(scope_id, origin_server_ts) INCLUDE (reply_root_id)
  WHERE reply_root_id IS NOT NULL;
