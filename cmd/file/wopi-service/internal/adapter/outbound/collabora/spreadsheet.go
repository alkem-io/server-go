package collabora

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"slices"
)

// Collabora serializes the page styles before the body of its flat ODF export. Copy the body as a stream
// so the print ranges and worksheet visibility stay as exported.
func fitSpreadsheetWidth(dst io.Writer, src io.Reader) error {
	var raw bytes.Buffer
	decoder := xml.NewDecoder(io.TeeReader(src, &raw))
	styled := false
	for {
		before := decoder.InputOffset()
		token, err := decoder.RawToken()
		if err != nil {
			return fmt.Errorf("read spreadsheet page styles: %w", err)
		}
		part := raw.Next(int(decoder.InputOffset() - before))
		if start, ok := token.(xml.StartElement); ok {
			switch start.Name {
			case xml.Name{Space: "office", Local: "body"}:
				if !styled {
					return fmt.Errorf("%w: spreadsheet has no page styles", ErrInvalidThumbnail)
				}
				_, err := io.Copy(dst, io.MultiReader(bytes.NewReader(part), &raw, src))
				return err
			case xml.Name{Space: "style", Local: "page-layout-properties"}:
				if err := writeFitPageLayout(dst, start, bytes.HasSuffix(part, []byte("/>"))); err != nil {
					return err
				}
				styled = true
				continue
			}
		}
		if _, err := dst.Write(part); err != nil {
			return err
		}
	}
}

func writeFitPageLayout(dst io.Writer, start xml.StartElement, empty bool) error {
	// RawToken gives the original prefixes. Keep them on the rewritten tag; the surrounding XML is copied.
	start.Name = xml.Name{Local: "style:page-layout-properties"}
	start.Attr = slices.DeleteFunc(start.Attr, func(attr xml.Attr) bool {
		return attr.Name.Space == "style" &&
			slices.Contains([]string{"scale-to", "scale-to-pages", "scale-to-X", "scale-to-Y"}, attr.Name.Local)
	})
	for i, attr := range start.Attr {
		if attr.Name.Space != "" {
			start.Attr[i].Name = xml.Name{Local: attr.Name.Space + ":" + attr.Name.Local}
		}
	}
	start.Attr = append(start.Attr, xml.Attr{Name: xml.Name{Local: "style:scale-to-X"}, Value: "1"})
	encoder := xml.NewEncoder(dst)
	if err := encoder.EncodeToken(start); err != nil {
		return err
	}
	if empty {
		if err := encoder.EncodeToken(start.End()); err != nil {
			return err
		}
	}
	return encoder.Flush()
}
