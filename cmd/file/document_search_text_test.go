package main

import (
	"archive/zip"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestDocumentSearchTextFormats(t *testing.T) {
	// These documents were generated from synthetic Writer, Calc and Impress
	// fixtures. Their markers occur only in body text, tabs, cells or notes.
	for _, source := range []struct {
		name, format string
		want         []string
	}{
		{"body.docx", "docx", []string{"searchextractbody"}},
		{"body.odt", "odt", []string{"searchextractbody"}},
		{"body.pdf", "pdf", []string{"searchextractbody"}},
		{"sheet.xlsx", "xlsx", []string{"sheetnamewitness", "displaycellwitness"}},
		{"sheet.ods", "ods", []string{"sheetnamewitness", "displaycellwitness"}},
		{"slides.pptx", "pptx", []string{"slidetextwitness", "speakernotewitness"}},
		{"slides.odp", "odp", []string{"slidetextwitness", "speakernotewitness"}},
	} {
		t.Run(source.format, func(t *testing.T) {
			body, err := os.ReadFile(filepath.Join("testdata/search", source.name))
			require.NoError(t, err)
			text, err := extractSearchText(t.Context(), source.format, body)
			require.NoError(t, err)
			for _, term := range source.want {
				require.Contains(t, text, term)
			}
		})
	}
	rtf, err := extractSearchText(t.Context(), "rtf", []byte(`{\rtf1\ansi The \b RTFwitness\b0\par}`))
	require.NoError(t, err)
	require.Contains(t, rtf, "RTFwitness")
	csv, err := extractSearchText(t.Context(), "csv", []byte("cell1,cell2\ncell3,cell4"))
	require.NoError(t, err)
	require.Contains(t, csv, "cell1 cell2 cell3 cell4")
	_, err = extractSearchText(t.Context(), "docx", []byte("unreadable"))
	require.Error(t, err)
}

func TestDocumentSearchTextKeepsLegacyLength(t *testing.T) {
	// A Writer document whose body is replaced by one paragraph far over the 32 KiB index field bound.
	source, err := zip.OpenReader("testdata/search/body.docx")
	require.NoError(t, err)
	defer func() { require.NoError(t, source.Close()) }()
	var document bytes.Buffer
	writer := zip.NewWriter(&document)
	for _, part := range source.File {
		if part.Name != "word/document.xml" {
			require.NoError(t, writer.Copy(part))
			continue
		}
		reader, err := part.Open()
		require.NoError(t, err)
		body, err := io.ReadAll(reader)
		require.NoError(t, err)
		require.Contains(t, string(body), "searchextractbody")
		replaced, err := writer.Create(part.Name)
		require.NoError(t, err)
		_, err = io.WriteString(replaced, strings.Replace(string(body), "searchextractbody",
			strings.Repeat("слово ", 20_000)+"searchtailwitness", 1))
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	text, err := extractSearchText(t.Context(), "docx", document.Bytes())
	require.NoError(t, err)
	require.Greater(t, len(text), 200<<10)
	require.Contains(t, clipSearchText(text), "searchtailwitness")

	almost := strings.Repeat("a", searchTextLimit-1)
	require.Equal(t, almost, clipSearchText(almost+"😀tail"), "a two-unit character over the limit is left out whole")
	require.Equal(t, almost+"é", clipSearchText(almost+"éé"))
	// Three bytes a character: the CSV reader must read past searchTextLimit bytes to reach as many characters.
	cells, err := searchCSVText(strings.NewReader(strings.Repeat(strings.Repeat("€", 99)+"\n", 15_000)))
	require.NoError(t, err)
	require.Equal(t, searchTextLimit, utf8.RuneCountInString(clipSearchText(cells)))
}
