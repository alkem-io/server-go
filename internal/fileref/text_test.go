package fileref

import (
	"testing"

	"github.com/google/uuid"
)

func TestTextKeepsExternalURLSpansAndFindsAdjacentMarkdown(t *testing.T) {
	id := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	destination := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	path, copied := Prefix+id.String(), Prefix+destination.String()
	link, rewritten := "[file]("+path+")", "[file]("+copied+")"
	const external = "https://external.example/page"

	for _, tc := range []struct{ name, input, want string }{
		{"external query", external + "?next=" + path, external + "?next=" + path},
		{"external fragment", external + "#next=" + path, external + "#next=" + path},
		{"prose label", "Source:" + link, "Source:" + rewritten},
		{"Unicode space", external + "\u00a0" + link, external + "\u00a0" + rewritten},
		{"comma before Markdown", external + "," + link, external + "," + rewritten},
		{"query containing Markdown", external + "?next=a," + link, external + "?next=a," + link},
		{"fragment containing Markdown", external + "#next=a," + link, external + "#next=a," + link},
		{"apostrophe inside external URL", external + "'" + link, external + "'" + link},
		{"URL label", "[https://example.test](" + path + ")", "[https://example.test](" + copied + ")"},
		{"URL label after whitespace", "[see https://example.test](" + path + ")", "[see https://example.test](" + copied + ")"},
		{"nested URL label", "[see [https://example.test]](" + path + ")", "[see [https://example.test]](" + copied + ")"},
		{"dot segments", "[file](/api/files/../files/" + id.String() + ")", rewritten},
		{"encoded dot segments", "[file](/api/files/%2e%2e/files/" + id.String() + ")", rewritten},
		{"Markdown entities", "[file](&#47;api&#x2f;files&sol;" + id.String() + ")", rewritten},
		{"HTML entities", `<img src="&#47;api&#47;files&#47;` + id.String() + `">`, `<img src="` + copied + `">`},
		{"external dot segments", "https://external.example/api/files/../files/" + id.String(), "https://external.example/api/files/../files/" + id.String()},
		{"adjacent Markdown links", "[external](" + external + ")" + link, "[external](" + external + ")" + rewritten},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Text(tc.input, "https://local.example", Mapped(map[uuid.UUID]uuid.UUID{id: destination}))
			if got != tc.want {
				t.Fatalf("rewritten text = %q, want %q", got, tc.want)
			}
		})
	}
}
