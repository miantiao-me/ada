package ada

import "testing"

func TestFrontmatterPartialBOM(t *testing.T) {
	for _, prefix := range []string{"\xef", " \xbb\t\xbf\xef\r\n"} {
		meta, body, err := frontmatter(prefix + "---\r\ndescription: Review a file\r\n---\r\nReview $1.\r\n")
		if err != nil || meta["description"] != "Review a file" || body != "Review $1." {
			t.Errorf("parse after prefix %q = %v, %q, %v", prefix, meta, body, err)
		}
	}
	meta, body, err := frontmatter(" \t\xefPlain Markdown.\r\n")
	if err != nil || len(meta) != 0 || body != "\xefPlain Markdown." {
		t.Errorf("parse plain file = %v, %q, %v", meta, body, err)
	}
}
