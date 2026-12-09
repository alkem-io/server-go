package kind

// RoomAttachmentMIME restricts a room kind's attachments to the listed MIME types; a kind not listed takes what its
// bucket allows. Matrix uses the legacy image list (room.attachment.send.ts:18–23,47) for all comment rooms.
var RoomAttachmentMIME = map[string][]string{"comments": {"image/jpeg", "image/png", "image/webp", "image/gif"}}
