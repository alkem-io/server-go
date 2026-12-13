package fileref

import (
	"encoding/json"
	"fmt"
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
		{"dot segments", "[file](/api/files/../files/" + id.String() + ")", "[file](/api/files/../files/" + destination.String() + ")"},
		{"encoded dot segments", "[file](/api/files/%2e%2e/files/" + id.String() + ")", "[file](/api/files/%2e%2e/files/" + destination.String() + ")"},
		{"surviving ID", path + "/" + id.String() + "/..#" + id.String(), copied + "/" + id.String() + "/..#" + id.String()},
		{"encoded ID", Prefix + "%31" + id.String()[1:] + "?a=%2F", copied + "?a=%2F"},
		{"Markdown entities", "[file](&#47;api&#x2f;files&sol;" + id.String() + ")", "[file](&#47;api&#x2f;files&sol;" + destination.String() + ")"},
		{"Markdown escapes", `[file](\/api\/files\/` + id.String() + `)`, `[file](\/api\/files\/` + destination.String() + `)`},
		{"HTML entities", `<img src="&#47;api&#47;files&#47;` + id.String() + `">`, `<img src="&#47;api&#47;files&#47;` + destination.String() + `">`},
		{"old occurrence", path + "?owner=" + id.String() + "&slot=avatar", copied},
		{"keep the original size parameter", path + "?owner=" + id.String() + "&amp;size=small&amp;slot=avatar#keep", copied + "?size=small#keep"},
		{"keep the original query bytes", path + "?size=small&%6fwner=" + id.String() + "&slot=avatar&copy=1", copied + "?size=small&copy=1"},
		{"literal query and fragment", path + "?download=1&copy=1#" + id.String(), copied + "?download=1&copy=1#" + id.String()},
		{"ambiguous browser authority", `<a href="///external.example/..` + path + `">file</a>`, `<a href="///external.example/..` + path + `">file</a>`},
		{"scheme-relative authority", "//local.example" + path, "//local.example" + path},
		{"mixed slash authority", `/\external.example/..` + path, `/\external.example/..` + path},
		{"backslash authority", `\\external.example/..` + path, `\\external.example/..` + path},
		{"backslash after scheme", `https:/\external.example/..` + path, `https:/\external.example/..` + path},
		{"same-origin absolute", "https://local.example" + path, "https://local.example" + copied},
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

func TestMessagePreservesEncodedHTMLAttributes(t *testing.T) {
	id := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	destination := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	const image = `<img src="/api/files/%s?q=&quot;x onerror=alert(1) data-x=y">`
	body := map[string]string{"formatted_body": fmt.Sprintf(image, id), "body": Prefix + id.String() + "?download=1&copy=1"}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(Message(raw, "", Mapped(map[uuid.UUID]uuid.UUID{id: destination})), &body); err != nil {
		t.Fatal(err)
	}
	if body["formatted_body"] != fmt.Sprintf(image, destination) || body["body"] != Prefix+destination.String()+"?download=1&copy=1" {
		t.Fatalf("rewritten payload = %v", body)
	}
}
