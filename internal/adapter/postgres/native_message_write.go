package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/fileref"
	"github.com/alkem-io/server-go/internal/kind"
)

type nativeMessageWriter struct {
	store    *Store
	renderer app.NativeEventRenderer
}

func (s *Store) NativeMessageWriter(renderer app.NativeEventRenderer) app.NativeMessageWriteRepository {
	return &nativeMessageWriter{store: s, renderer: renderer}
}

const maxCommentLength = 2000

var commentMentionMarkup = regexp.MustCompile(`\[(@[^\]]+)\]\([^)]+\)`)

type nativeRoomMessage struct {
	room              uuid.UUID
	transaction, path string
	intent            kind.NativeMessageIntent
	target, root      *uuid.UUID
	relation          *string
	privilege         sqlc.AuthzPrivilege
	attachment        *app.SendMessageAttachment
	admission         sqlc.NativeMessageSendAllowedRow
	invocation        *uuid.UUID
}

func prepareRoomMessage(command app.NativeMessageCommand) (nativeRoomMessage, error) {
	var out nativeRoomMessage
	switch {
	case command.Send != nil:
		in := command.Send
		if in.FallingBack != nil && in.ThreadRoot == nil {
			return out, domain.ErrInvalid
		}
		out = nativeRoomMessage{
			room: in.RoomID, transaction: in.TransactionID, path: nativeEventPath("text", uuid.Nil),
			intent: kind.NativeMessageIntent{Action: "send", Body: in.Body, TextType: in.TextType, Format: in.Format, FormattedBody: in.FormattedBody,
				Mentions: in.Mentions, FallingBack: in.FallingBack, Extra: in.Extra},
			target: in.ReplyTo, root: in.ThreadRoot, privilege: sqlc.AuthzPrivilegeCREATEMESSAGE,
			attachment: in.Attachment,
			invocation: in.VCInvocation,
		}
		if out.target != nil {
			out.relation = new("reply")
			out.privilege = sqlc.AuthzPrivilegeCREATEMESSAGEREPLY
		} else if out.root != nil {
			out.privilege = sqlc.AuthzPrivilegeCREATEMESSAGEREPLY
		}
	case command.Edit != nil:
		in := command.Edit
		out = nativeRoomMessage{
			room: in.RoomID, transaction: in.TransactionID, path: nativeEventPath("replace", in.MessageID),
			intent: kind.NativeMessageIntent{Action: "edit", Body: in.Body, TextType: in.TextType, Format: in.Format, FormattedBody: in.FormattedBody,
				Mentions: in.Mentions, NewMentions: in.NewMentions, Extra: in.Extra},
			target: &in.MessageID, relation: new("replace"), privilege: sqlc.AuthzPrivilegeCREATEMESSAGE,
		}
	case command.AddReaction != nil:
		in := command.AddReaction
		out = nativeRoomMessage{
			room: in.RoomID, transaction: in.TransactionID, path: nativeEventPath("reaction", in.MessageID),
			intent: kind.NativeMessageIntent{Action: "reaction", Key: in.Key, Extra: in.Extra},
			target: &in.MessageID, relation: new("reaction"), privilege: sqlc.AuthzPrivilegeCREATEMESSAGEREACTION,
		}
	case command.Redact != nil:
		in := command.Redact
		out = nativeRoomMessage{
			room: in.RoomID, transaction: in.TransactionID, path: nativeEventPath("redaction", in.MessageID),
			intent: kind.NativeMessageIntent{Action: "redact", Reason: in.Reason},
			target: &in.MessageID, relation: new("redaction"), privilege: sqlc.AuthzPrivilegeDELETEMESSAGE,
		}
	default:
		return out, domain.ErrKindUnbound
	}
	if out.room == uuid.Nil || out.transaction == "" || out.target != nil && *out.target == uuid.Nil ||
		out.root != nil && *out.root == uuid.Nil {
		return nativeRoomMessage{}, domain.ErrInvalid
	}
	return out, nil
}

func (w *nativeMessageWriter) WriteNativeMessage(ctx context.Context, command app.NativeMessageCommand) (app.MessageWriteResult, error) {
	in, err := prepareRoomMessage(command)
	if err != nil {
		return app.MessageWriteResult{}, err
	}
	actor := app.ActorFrom(ctx)
	identity, ok := app.MessageIdentityFrom(ctx)
	if !ok || actor.Anonymous || (identity.Transport == app.MessageTransportServer) != (in.invocation != nil) {
		return app.MessageWriteResult{}, domain.ErrForbidden
	}
	kindName, payload, err := kind.PrepareNativeMessage(in.intent)
	if err != nil {
		return app.MessageWriteResult{}, err
	}
	if in.attachment != nil {
		kindName = "media"
	}
	retryKey := nativeRetryKey(actor.Effective, identity.DeviceID, in.room, in.path, in.transaction)
	retryParams := nativeMessageFingerprint(in, payload, retryKey[:])
	var result app.MessageWriteResult
	err = w.store.writeRoomMessage(ctx, func(ctx context.Context, tx *BoundStore) error {
		written, err := tx.insertNativeMessage(ctx, in, kindName, payload, retryParams, w.renderer)
		result = written
		return err
	})
	if err != nil {
		return app.MessageWriteResult{}, fmt.Errorf("write native room event: %w", mapErr(err))
	}
	return result, nil
}

// nativeEventPath is the request path, under the room, that writes a native event of the kind; a redaction names its
// target.
func nativeEventPath(kind string, target uuid.UUID) string {
	switch kind {
	case "reaction":
		return "send/m.reaction"
	case "redaction":
		return "redact/" + target.String()
	}
	return "send/m.room.message"
}

// nativeRetryKey is a write's retry key: one device's request, named by its transaction ID.
func nativeRetryKey(actor uuid.UUID, device string, room uuid.UUID, path, transaction string) [32]byte {
	return sha256.Sum256([]byte(actor.String() + "\x00" + device + "\x00PUT /rooms/" + room.String() + "/" + path + "\x00" + transaction))
}

// ownTransaction is the transaction ID of a write when the reading device made it, else empty. The retry key the
// write stored names its device, so the read recomputes it for the reader's device and no device is stored.
func ownTransaction(ctx context.Context, record app.MessageRecord, transaction string, retryKey []byte) string {
	identity, ok := app.MessageIdentityFrom(ctx)
	if transaction == "" || !ok || identity.Transport != app.MessageTransportMatrix {
		return ""
	}
	actor, target := app.ActorFrom(ctx).Effective, uuid.Nil
	if record.RelationID != nil {
		target = *record.RelationID
	}
	var key [32]byte
	switch record.Kind {
	case "call_notify":
		key = callSignalRetryKey(actor, identity.DeviceID, record.ScopeID, transaction)
	default:
		key = nativeRetryKey(actor, identity.DeviceID, record.ScopeID, nativeEventPath(record.Kind, target), transaction)
	}
	if !bytes.Equal(key[:], retryKey) {
		return ""
	}
	return transaction
}

func nativeMessageFingerprint(in nativeRoomMessage, payload, key []byte) sqlc.NativeMessageRetryParams {
	// The canonical JSON ends before the NUL. The three UUID slots have fixed width.
	encoded := make([]byte, 0, len(payload)+1+3*len(uuid.Nil))
	encoded = append(encoded, payload...)
	encoded = append(encoded, 0)
	var locator *uuid.UUID
	if in.attachment != nil {
		locator = &in.attachment.LocatorID
	}
	for _, id := range [3]*uuid.UUID{in.target, in.root, locator} {
		if id == nil {
			id = &uuid.Nil
		}
		encoded = append(encoded, id[:]...)
	}
	if in.attachment != nil {
		encoded = append(encoded, in.attachment.MediaType...)
		if in.attachment.Filename != nil {
			encoded = append(append(encoded, 0), (*in.attachment.Filename)...)
		}
	}
	sum := sha256.Sum256(encoded)
	return sqlc.NativeMessageRetryParams{RetryKey: key, RequestHash: sum[:]}
}

func (s *Store) writeRoomMessage(ctx context.Context, write func(context.Context, *BoundStore) error) error {
	return s.writeScopeMessage(ctx, func(ctx context.Context, bound *BoundStore) error {
		if err := bound.SetMessageIdentity(ctx); err != nil {
			return err
		}
		if identity, _ := app.MessageIdentityFrom(ctx); identity.Transport == app.MessageTransportMatrix {
			if err := bound.AssertDeviceBinding(ctx, nil); err != nil {
				return err
			}
		}
		return write(ctx, bound)
	})
}

// writeScopeMessage runs one message write transaction and runs it again when a concurrent writer took the scope's
// next origin_server_ts first (message_scope_id_origin_server_ts_key): every message insert takes
// greatest(now, max+1) for its scope, so the rerun reads the winner's row and orders after it.
func (s *Store) writeScopeMessage(ctx context.Context, write func(context.Context, *BoundStore) error) error {
	if s.transactionBound > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.transactionBound)
		defer cancel()
	}
	for {
		err := s.inTx(ctx, s.source, func(ctx context.Context, tx *pgscope.View) error {
			return s.BindView(tx).writeAccessChanges(ctx, write)
		})
		if s.view == nil && errors.Is(err, errMatrixMediaRetry) {
			continue
		}
		var pgErr *pgconn.PgError
		if s.view != nil || !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "message_scope_id_origin_server_ts_key" {
			return err
		}
	}
}

func (s *BoundStore) insertNativeMessage(ctx context.Context, in nativeRoomMessage, kindName string, payload []byte,
	retryParams sqlc.NativeMessageRetryParams, renderer app.NativeEventRenderer,
) (app.MessageWriteResult, error) {
	retry, err := s.q.NativeMessageRetry(ctx, retryParams)
	if err != nil {
		return app.MessageWriteResult{}, err
	}
	if retry.EventID != uuid.Nil {
		return replayNativeMessage(in.room, retry)
	}
	admission, err := s.q.NativeMessageSendAllowed(ctx, sqlc.NativeMessageSendAllowedParams{
		Room: in.room, Privilege: in.privilege, RelationTarget: in.target, ThreadRoot: in.root, EventKind: kindName,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return app.MessageWriteResult{}, domain.ErrForbidden
	}
	if err != nil {
		return app.MessageWriteResult{}, err
	}
	if admission.RoomKind == "comments" && in.invocation == nil && len(in.intent.Body) > maxCommentLength {
		// Match the composer: count the displayed mention label and use UTF-16 code units.
		body := commentMentionMarkup.ReplaceAllString(in.intent.Body, "$1")
		if len(utf16.Encode([]rune(body))) > maxCommentLength {
			return app.MessageWriteResult{}, domain.ErrInvalid
		}
	}
	in.admission = admission
	reactionRetry, err := s.checkDuplicateReaction(ctx, in, retryParams)
	if err != nil {
		return app.MessageWriteResult{}, err
	}
	if reactionRetry != nil {
		return replayNativeMessage(in.room, *reactionRetry)
	}
	written, err := s.commitNativeMessage(ctx, in, kindName, payload, retryParams, renderer)
	// A concurrent winner can fill the quota after our first replay lookup.
	if errors.Is(err, app.ErrFileQuota) {
		prior, lookupErr := s.q.NativeMessageRetry(ctx, retryParams)
		if lookupErr == nil && prior.EventID != uuid.Nil {
			return app.MessageWriteResult{}, errMatrixMediaRetry
		}
	}
	return written, err
}

func (s *BoundStore) commitNativeMessage(ctx context.Context, in nativeRoomMessage, kindName string, payload []byte,
	retryParams sqlc.NativeMessageRetryParams, renderer app.NativeEventRenderer,
) (app.MessageWriteResult, error) {
	params := sqlc.InsertNativeMessageParams{
		Room: in.room, RelationTarget: in.target, RelationKind: in.relation, ThreadRoot: in.root,
		EventKind: kindName, Payload: payload, RetryKey: retryParams.RetryKey, RequestHash: retryParams.RequestHash,
		Invocation: in.invocation,
	}
	// Only a Matrix client chose the transaction ID; a server write's is its own, and none is stored.
	if identity, _ := app.MessageIdentityFrom(ctx); identity.Transport == app.MessageTransportMatrix {
		params.TransactionID = &in.transaction
	}
	var media *app.MessageFileView
	if in.attachment != nil {
		admitted, err := s.attachMatrixMedia(ctx, in.room, *in.attachment)
		if err != nil {
			return app.MessageWriteResult{}, err
		}
		media = &admitted
		in.intent.FileID, in.intent.LocatorID, in.intent.MediaType = &media.FileID, &media.LocatorID, in.attachment.MediaType
		in.intent.Filename = in.attachment.Filename
		_, params.Payload, err = kind.PrepareNativeMessage(in.intent)
		if err != nil {
			return app.MessageWriteResult{}, err
		}
		params.MediaFile, params.MediaLocator = &media.FileID, &media.LocatorID
	}
	result, origin, err := s.persistNativeEvent(ctx, &params)
	if err != nil || result.Outcome == app.MessageReplayed {
		return result, err
	}
	sender := app.ActorFrom(ctx).Effective
	record := app.MessageRecord{
		ID: *result.RecordID, ScopeID: in.room, Kind: kindName, SenderID: &sender, RelationID: in.target, ReplyRootID: in.root,
		Payload: params.Payload, OriginServerTS: time.UnixMilli(origin), Media: media,
	}
	if in.relation != nil {
		record.RelationKind = *in.relation
	}
	if err := app.AdmitNativeEventSize(renderer, record); err != nil {
		return app.MessageWriteResult{}, err
	}
	if err := s.recordNativeMessageChange(ctx, in, record); err != nil {
		return app.MessageWriteResult{}, err
	}
	return result, nil
}

func (s *BoundStore) persistNativeEvent(ctx context.Context, params *sqlc.InsertNativeMessageParams) (app.MessageWriteResult, int64, error) {
	// The retry fingerprint remains that of the request. The stored event uses room-owned files.
	ids := fileref.IDs(func(visit func(uuid.UUID) uuid.UUID) { fileref.Message(params.Payload, s.fileOrigin, visit) })
	copies, err := s.copyTextFiles(ctx, params.Room, ids)
	if err != nil {
		return app.MessageWriteResult{}, 0, err
	}
	params.Payload = fileref.Message(params.Payload, s.fileOrigin, fileref.Mapped(copies))
	event, err := s.q.InsertNativeMessage(ctx, *params)
	if err == nil && event.InvocationStale {
		err = pgx.ErrNoRows
	}
	if errors.Is(err, pgx.ErrNoRows) && params.RetryKey != nil {
		retry, err := s.q.NativeMessageRetry(ctx, sqlc.NativeMessageRetryParams{
			RetryKey: params.RetryKey, RequestHash: params.RequestHash,
		})
		if err != nil {
			return app.MessageWriteResult{}, 0, err
		}
		// A reset can retire the invocation after the reply was admitted. A real retry still wins.
		if event.InvocationStale && retry.EventID == uuid.Nil {
			return app.MessageWriteResult{}, 0, pgx.ErrNoRows
		}
		if (params.MediaFile != nil || len(copies) != 0) && retry.EventID != uuid.Nil {
			// Roll back the losing copy and locator before replaying the stored event.
			return app.MessageWriteResult{}, 0, errMatrixMediaRetry
		}
		result, err := replayNativeMessage(params.Room, retry)
		return result, 0, err
	}
	if err != nil {
		return app.MessageWriteResult{}, 0, err
	}
	return app.MessageWriteResult{RecordID: &event.ID, ScopeID: params.Room, Outcome: app.MessageInserted}, event.OriginServerTs, nil
}

func (s *BoundStore) recordNativeRedaction(ctx context.Context, room, target, event uuid.UUID) (bool, error) {
	if err := s.retireRedactedMedia(ctx, room, target); err != nil {
		return false, err
	}
	redacted, err := s.q.RecordNativeMessageRedaction(ctx, sqlc.RecordNativeMessageRedactionParams{
		Room: room, Target: target, Redaction: event,
	})
	if err != nil || !redacted.WasLatest {
		return redacted.Removed, err
	}
	// Read the remaining timeline after updating the count so a committed send or redaction is visible here.
	return redacted.Removed, s.q.RefreshNativeRoomLastMessage(ctx, room)
}

func (s *BoundStore) checkDuplicateReaction(ctx context.Context, in nativeRoomMessage, retryParams sqlc.NativeMessageRetryParams) (*sqlc.NativeMessageRetryRow, error) {
	if in.intent.Action != "reaction" {
		return nil, nil
	}
	duplicate, err := s.q.NativeMessageReactionExists(ctx, sqlc.NativeMessageReactionExistsParams{
		Room: in.room, Target: *in.target, ReactionKey: in.intent.Key,
	})
	if err != nil || !duplicate {
		return nil, err
	}
	// A matching transaction may have committed since the initial retry lookup.
	retry, err := s.q.NativeMessageRetry(ctx, retryParams)
	if err != nil {
		return nil, err
	}
	if retry.EventID == uuid.Nil {
		return nil, app.ErrDuplicateReaction
	}
	return &retry, nil
}

func replayNativeMessage(room uuid.UUID, retry sqlc.NativeMessageRetryRow) (app.MessageWriteResult, error) {
	if retry.EventID == uuid.Nil {
		return app.MessageWriteResult{}, errors.New("native message conflict has no stored event")
	}
	if !retry.Matches {
		return app.MessageWriteResult{}, domain.ErrConflict
	}
	return app.MessageWriteResult{RecordID: &retry.EventID, ScopeID: room, Outcome: app.MessageReplayed}, nil
}
