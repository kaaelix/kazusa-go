package markdown

import "testing"

func TestReadFrontmatter(t *testing.T) {
	type meta struct {
		Name string `yaml:"name"`
		Age  int    `yaml:"age"`
	}
	data, body, err := ReadFrontmatter[meta]("---\nname: Kazusa\nage: 16\n---\n\nHello world!\n")
	if err != nil || data.Name != "Kazusa" || data.Age != 16 || body != "Hello world!" {
		t.Fatalf("unexpected result: %+v %q %v", data, body, err)
	}
	d2, b2, _ := ReadFrontmatter[meta]("Just body.")
	if d2.Name != "" || b2 != "Just body." {
		t.Fatalf("unexpected no-frontmatter result: %+v %q", d2, b2)
	}
	d3, b3, _ := ReadFrontmatter[meta]("---\n: : [bad yaml\n---\nBody kept.")
	if d3.Name != "" || b3 != "Body kept." {
		t.Fatalf("unexpected broken-yaml result: %+v %q", d3, b3)
	}
}
