-- alkem-io/server-go#237: the Matrix thread list walks a room's thread replies newest first in this index, to the page.
CREATE INDEX idx_message_thread_reply ON public.message(scope_id, origin_server_ts) WHERE reply_root_id IS NOT NULL;
