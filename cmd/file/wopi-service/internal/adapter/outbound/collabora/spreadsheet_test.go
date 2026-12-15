package collabora

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSpreadsheetPDFUsesOnePageWide(t *testing.T) {
	const styles = `<office:document xmlns:office="urn:o" xmlns:style="urn:s" xmlns:table="urn:t" xmlns:fo="urn:fo">
<office:automatic-styles>
<style:page-layout-properties fo:margin-left="0.5in" style:scale-to="80%" style:scale-to-pages="2"/>
<style:page-layout-properties style:scale-to-X="2" style:scale-to-Y="4"><style:background-image/></style:page-layout-properties>
</office:automatic-styles>`
	const body = `<office:body><table:table table:print-ranges="Sheet.A1:Sheet.J180" table:style-name="Hidden"/></office:body></office:document>`
	for _, extension := range []string{"xlsx", "xls", "ods", "csv"} {
		t.Run(extension, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				part, header, err := r.FormFile("data")
				if !assert.NoError(t, err) {
					return
				}
				defer func() { _ = part.Close() }()
				content, err := io.ReadAll(part)
				if !assert.NoError(t, err) {
					return
				}
				switch r.URL.Path {
				case "/cool/convert-to/fods":
					assert.Equal(t, "source."+extension, header.Filename)
					assert.Equal(t, "stored spreadsheet", string(content))
					_, _ = io.WriteString(w, styles+body)
				case "/cool/convert-to/pdf":
					assert.Equal(t, "source.fods", header.Filename)
					assert.Equal(t, 2, strings.Count(string(content), `style:scale-to-X="1"`))
					assert.NotContains(t, string(content), "style:scale-to-Y")
					assert.NotContains(t, string(content), "style:scale-to-pages")
					assert.NotContains(t, string(content), `style:scale-to="`)
					assert.Contains(t, string(content), `fo:margin-left="0.5in"`)
					assert.Contains(t, string(content), "<style:background-image/>")
					assert.True(t, strings.HasSuffix(string(content), body))
					_, _ = io.WriteString(w, "%PDF-")
				default:
					t.Errorf("unexpected conversion %s", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			pdf, err := NewThumbnailClient(server.URL).ConvertToPDF(t.Context(), extension, strings.NewReader("stored spreadsheet"))
			require.NoError(t, err)
			defer func() { _ = pdf.Close() }()
			got, err := io.ReadAll(pdf)
			require.NoError(t, err)
			require.Equal(t, "%PDF-", string(got))
		})
	}
}
