package nats

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/logging"
)

type vcCompletionLogMessage struct{ jetstream.Msg }

func (vcCompletionLogMessage) Metadata() (*jetstream.MsgMetadata, error) {
	return &jetstream.MsgMetadata{Sequence: jetstream.SequencePair{Stream: 42}}, nil
}

func TestVCCompletionWarningKeepsSafeFields(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	client := Client{logger: logging.New(&output, "core", logging.Settings{})}
	invocation := uuid.New()
	client.warnVCCompletion("VC completion admission failed", vcCompletionLogMessage{}, invocation,
		logging.Diagnostic("record result").Wrap(errors.New("private completion content")))

	var fields map[string]any
	require.NoError(t, json.Unmarshal(output.Bytes(), &fields))
	require.Equal(t, invocation.String(), fields["invocationId"])
	require.Equal(t, float64(42), fields["streamSequence"])
	require.Equal(t, "record result", fields["errorMessage"])
	require.NotContains(t, output.String(), "private completion content")
}
