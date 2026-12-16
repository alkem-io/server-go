//go:build integration

package collabora

import (
	"bytes"
	"flag"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/mgilbir/pdf0"
	"github.com/stretchr/testify/require"
)

var collaboraPDFTestURL = flag.String("collabora-pdf-test-url", "", "Collabora URL for the spreadsheet PDF integration test")

// The synthetic workbooks contain ten wide columns, 180 rows and a hidden sheet. The landscape
// workbook specifies A4 and a print range that excludes a marker below the last printable row.
func TestSpreadsheetPDFPaginationWithCollabora(t *testing.T) {
	if *collaboraPDFTestURL == "" {
		t.Skip("set -collabora-pdf-test-url to run against Collabora CODE and pdftotext")
	}
	client := NewThumbnailClient(*collaboraPDFTestURL)
	for _, fixture := range []struct {
		file, extension string
		before, after   int
	}{
		{"wide.xlsx", "xlsx", 16, 2},
		{"wide-landscape.xlsx", "xlsx", 10, 3},
		{"wide.xlsx", "ods", 0, 2},
		{"wide.xlsx", "xls", 0, 2},
		{"wide.xlsx", "csv", 0, 4},
	} {
		t.Run(fixture.extension+"/"+fixture.file, func(t *testing.T) {
			source, err := os.ReadFile("testdata/" + fixture.file)
			require.NoError(t, err)
			if fixture.extension != "xlsx" {
				exported, err := client.post(t.Context(), "/cool/convert-to/"+fixture.extension, "", "xlsx", bytes.NewReader(source))
				require.NoError(t, err)
				defer func() { _ = exported.Close() }()
				source, err = io.ReadAll(exported)
				require.NoError(t, err)
			}
			if fixture.before != 0 {
				before, err := client.post(t.Context(), "/cool/convert-to/pdf", "", fixture.extension, bytes.NewReader(source))
				require.NoError(t, err)
				first, _ := spreadsheetPDFText(t, before, fixture.before)
				require.Contains(t, first, "A-001")
				require.NotContains(t, first, "J-001")
			}

			after, err := client.ConvertToPDF(t.Context(), fixture.extension, bytes.NewReader(source))
			require.NoError(t, err)
			first, all := spreadsheetPDFText(t, after, fixture.after)
			require.Contains(t, first, "A-001")
			require.Contains(t, first, "J-001")
			require.Contains(t, all, "J-180")
			require.NotContains(t, all, "HIDDEN-SHEET-PROBE")
			require.NotContains(t, all, "OUTSIDE-PRINT-AREA")
		})
	}
}

func spreadsheetPDFText(t *testing.T, body io.ReadCloser, wantPages int) (first, all string) {
	t.Helper()
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(body)
	require.NoError(t, err)
	pdf, err := pdf0.Read(bytes.NewReader(data), int64(len(data)))
	require.NoError(t, err)
	require.Equal(t, wantPages, pdf.PageCount())
	command := exec.CommandContext(t.Context(), "pdftotext", "-layout", "-", "-")
	command.Stdin = bytes.NewReader(data)
	text, err := command.Output()
	require.NoError(t, err)
	first, _, _ = strings.Cut(string(text), "\f")
	return first, string(text)
}
