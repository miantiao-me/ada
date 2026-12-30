package ada

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
)

func TestWorkspaceDirectoryAttachmentsUseAbsolutePath(t *testing.T) {
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "notes.txt"), []byte("hi\n"), 0600); err != nil {
		t.Fatal(err)
	}
	local, err := Attachment(cwd, ".")
	if err != nil {
		t.Fatal(err)
	}
	mentioned, notes := mentions(Scope{Session: Session{CWD: cwd}}, "@.")
	if len(mentioned) != 1 || notes != "" {
		t.Fatalf("mention returned %v, %q", mentioned, notes)
	}
	if !strings.Contains(local.Text, `path="`+cwd+`"`) || !strings.Contains(local.Text, "\nnotes.txt\n") || local.Text != mentioned[0].Text {
		t.Fatalf("workspace attachment = %q, mention = %q", local.Text, mentioned[0].Text)
	}
}

func TestLocalAttachmentsTreatBareTildeAsAFileName(t *testing.T) {
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if _, err := Attachment(cwd, "~"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file named ~: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "~"), []byte("workspace fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "notes.txt"), []byte("home fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	local, err := Attachment(cwd, "~")
	if err != nil || !strings.Contains(local.Text, `<attached-file path="~">`) || !strings.Contains(local.Text, "workspace fixture") {
		t.Fatalf("file named ~: %q, %v", local.Text, err)
	}
	mentioned, notes := mentions(Scope{Session: Session{CWD: cwd}}, "@~")
	if len(mentioned) != 1 || mentioned[0].Text != local.Text || notes != "" {
		t.Fatalf("mention returned %v, %q", mentioned, notes)
	}
	fromHome, err := Attachment(cwd, "~/notes.txt")
	if err != nil || !strings.Contains(fromHome.Text, "home fixture") {
		t.Fatalf("attachment from home: %q, %v", fromHome.Text, err)
	}
}

func TestAttachmentTextProbeBoundary(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	for _, tc := range []struct {
		name, data string
		binary     bool
	}{
		{"split-rune", strings.Repeat("x", mediaProbeBytes-1) + "é\n", false},
		{"invalid-following-byte", strings.Repeat("x", mediaProbeBytes-1) + "\xc3x\n", false},
		{"invalid-continuations", strings.Repeat("\x80", mediaProbeBytes+1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := tc.name + ".txt"
			if err := os.WriteFile(filepath.Join(dir, name), []byte(tc.data), 0600); err != nil {
				t.Fatal(err)
			}
			file, fileErr := Attachment(dir, name)
			upload, uploadErr := environment(nil).uploadAttachment(name, "text/plain", []byte(tc.data))
			if fileErr != nil || uploadErr != nil {
				t.Fatalf("file error %v, upload error %v", fileErr, uploadErr)
			}
			for source, block := range map[string]wire.Block{"file": file, "upload": upload} {
				if block.Type != "text" || !strings.HasPrefix(block.Text, "<attached-file ") || strings.Contains(block.Text, `binary="true"`) != tc.binary {
					t.Errorf("%s classified attachment as binary=%t, want %t", source, strings.Contains(block.Text, `binary="true"`), tc.binary)
				}
			}
		})
	}
}

func TestTextAttachmentStillChecksDocumentSignature(t *testing.T) {
	dir := t.TempDir()
	const prefix = " %PDF-"
	text := prefix + strings.Repeat("a", mediaProbeBytes-1-len(prefix)) + "好\n"
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Attachment(dir, "notes.txt"); err == nil || !strings.Contains(err.Error(), "invalid document") {
		t.Fatalf("document mistaken for plain text, err = %v", err)
	}
}

func TestFileMentionsAcceptGroupedLineNumbers(t *testing.T) {
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("prologue\n", 11) + "first\nsecond\nepilogue\n"
	if err := os.WriteFile(filepath.Join(cwd, "notes.txt"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	blocks, notes := mentions(Scope{Session: Session{CWD: cwd}}, "See @notes.txt:1_2-1__3. Ignore @notes.txt:_12 and @notes.txt:13_.")
	if len(blocks) != 1 || notes != "" {
		t.Fatalf("mention returned %v, %q", blocks, notes)
	}
	text := blocks[0].Text
	if !strings.Contains(text, `lines="12-13"`) || !strings.Contains(text, "    12\tfirst\n    13\tsecond\n") || strings.Contains(text, "epilogue") || strings.Contains(text, "prologue") {
		t.Fatalf("line range contents = %q", text)
	}
}

func TestPastedImages(t *testing.T) {
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Permissions: Rules{Deny: []string{"read(blocked.jpg)"}}}
	data := []byte("\xff\xd8\xff\xe0")
	for _, name := range []string{"CleanShot @2x.jpg", "blocked.jpg", ".env.jpg"} {
		if err := os.WriteFile(filepath.Join(cwd, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cwd, "text.jpg"), []byte("private text"), 0600); err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(cwd, "CleanShot @2x.jpg")
	blocks, err := cfg.PastedImages(cwd, []string{image})
	if err != nil || len(blocks) != 1 || blocks[0].Type != "image" || blocks[0].Source["media_type"] != "image/jpeg" ||
		blocks[0].Source["data"] != base64.StdEncoding.EncodeToString(data) || strings.Contains(wire.JSON(blocks), "CleanShot") {
		t.Fatalf("image = %+v, %v", blocks, err)
	}
	for _, name := range []string{"blocked.jpg", ".env.jpg", "missing.jpg", "text.jpg", "."} {
		blocks, err := cfg.PastedImages(cwd, []string{image, filepath.Join(cwd, name)})
		if err == nil || len(blocks) != 0 || strings.Contains(err.Error(), cwd) {
			t.Errorf("%q returned %+v, %v", name, blocks, err)
		}
	}
}

func TestPastedImagesResolveSymlinkBeforeParentDirectory(t *testing.T) {
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	camera := filepath.Join(cwd, "photos", "camera")
	if err := os.MkdirAll(camera, 0700); err != nil {
		t.Fatal(err)
	}
	createTestSymlink(t, camera, filepath.Join(cwd, "link"))
	writeConfigFixture(t, filepath.Join(cwd, "pic.jpg"), "\xff\xd8\xff\xe0root")
	writeConfigFixture(t, filepath.Join(cwd, "photos", "pic.jpg"), "\xff\xd8\xff\xe0photos")
	relative := filepath.FromSlash("link/../pic.jpg")
	absolute := joinPathSpelling(cwd, relative)
	want, err := os.ReadFile(absolute)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{env: environment{"HOME": cwd, "USERPROFILE": cwd}}
	for _, path := range []string{absolute, relative, "~/" + relative} {
		blocks, err := cfg.PastedImages(cwd, []string{path})
		if err != nil || len(blocks) != 1 || blocks[0].Source["data"] != base64.StdEncoding.EncodeToString(want) {
			t.Fatalf("pasting %q returned %+v, %v, want the file opened by the OS", path, blocks, err)
		}
	}
	rules := []string{"read(pic.jpg)"}
	if runtime.GOOS != "windows" {
		rules = append(rules, "read(photos/pic.jpg)")
	}
	for _, rule := range rules {
		cfg.Permissions.Deny = []string{rule}
		if blocks, err := cfg.PastedImages(cwd, []string{absolute}); err == nil || !strings.Contains(err.Error(), "denied by") || len(blocks) != 0 {
			t.Fatalf("%s returned %+v, %v", rule, blocks, err)
		}
	}
	// The intended file can disappear between a paste and submission.
	// A similarly named file must never take its place.
	cfg.Permissions.Deny = nil
	if err := os.Remove(absolute); err != nil {
		t.Fatal(err)
	}
	if blocks, err := cfg.PastedImages(cwd, []string{absolute}); err == nil || len(blocks) != 0 {
		t.Fatalf("missing image returned %+v, %v", blocks, err)
	}
}

func TestImageAttachmentSizeLimit(t *testing.T) {
	// Headers at 8000x2 and 8001x2. Only the dimension metadata is needed.
	for _, tc := range []struct{ name, accepted, rejected string }{
		{"PNG", "89504e470d0a1a0a0000000d4948445200001f4000000002", "89504e470d0a1a0a0000000d4948445200001f4100000002"},
		{"GIF", "474946383961401f0200", "474946383961411f0200"},
		{"JPEG SOF3", "ffd8ffe000040000ffc300080800021f40", "ffd8ffe000040000ffc300080800021f41"},
		{"VP8", "524946461811000057454250565038200c110000f076009d012a401f0200", "524946469610000057454250565038208a100000b07a009d012a411f0200"},
		{"VP8L", "5249464664000000574542505650384c570000002f3f5f0000398048da1f", "5249464664000000574542505650384c570000002f405f0000398048da1f"},
		{"VP8X", "524946469a11000057454250565038580a000000100000003f1f00010000", "524946461a11000057454250565038580a00000010000000401f00010000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := hex.DecodeString(tc.accepted)
			if err != nil {
				t.Fatal(err)
			}
			result, handled := readMedia(bufio.NewReaderSize(bytes.NewReader(data), 8192), int64(len(data)), "fixture")
			if !handled || result.IsError || len(result.Media) != 1 || !strings.Contains(result.Content, "8000x2") {
				t.Fatalf("valid image attachment: %+v", result)
			}
			data, err = hex.DecodeString(tc.rejected)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Image(data); err == nil || err.Error() != "image is larger than 8000x8000 pixels" {
				t.Fatalf("oversized WebP error = %v", err)
			}
		})
	}
}

func TestMediaFileReadLimits(t *testing.T) {
	dir := t.TempDir()
	writeMedia := func(name, header string, size int64) string {
		t.Helper()
		path := filepath.Join(dir, name)
		file, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if _, err := file.WriteString(header); err != nil {
			t.Fatal(err)
		}
		if err := file.Truncate(size); err != nil {
			t.Fatal(err)
		}
		return path
	}
	image := writeMedia("limit.png", "\x89PNG\r\n\x1a\n", maxImageBytes)
	if block, err := ImageFile(image); err != nil || block.Type != "image" {
		t.Errorf("--image at 5 MiB: type=%q, error=%v", block.Type, err)
	}
	voice := writeMedia("limit.wav", "RIFF\x00\x00\x00\x00WAVE", maxMediaFileBytes)
	if _, err := Attachment(dir, "limit.wav"); err == nil || err.Error() != "StreamTooLong" {
		t.Errorf("--file at 20 MiB: error=%v", err)
	}
	for _, path := range []string{image, voice} {
		name := filepath.Base(path)
		out := environment(nil).readPath(dir, path, name)
		if !out.IsError || out.Content != "cannot read "+name+": StreamTooLong" {
			t.Errorf("read at the limit: %s, error=%t", out.Content, out.IsError)
		}
	}
	if err := os.Truncate(image, maxImageBytes+1); err != nil {
		t.Fatal(err)
	}
	if _, err := ImageFile(image); err == nil || err.Error() != "cannot read image "+image {
		t.Errorf("--image over 5 MiB: error=%v", err)
	}
	if err := os.Truncate(voice, maxMediaFileBytes+1); err != nil {
		t.Fatal(err)
	}
	if block, err := Attachment(dir, "limit.wav"); err != nil || !strings.Contains(block.Text, `bytes="20971521" binary="true"`) {
		t.Errorf("--file over 20 MiB: %q, error=%v", block.Text, err)
	}
	if out := environment(nil).readPath(dir, voice, "limit.wav"); !out.IsError || out.Content != "cannot show limit.wav: image is larger than 5 MB" {
		t.Errorf("read over 20 MiB: %s, error=%t", out.Content, out.IsError)
	}
}

func TestDecodeAttachmentData(t *testing.T) {
	for _, tc := range []struct {
		data, decoded, problem string
		limit                  int
	}{
		{data: " \r\nZg==\t ", decoded: "f", limit: 1},
		{data: "Zg\r\n==", problem: "invalid base64 data", limit: 8},
		{data: "Zh==", problem: "invalid base64 data", limit: 1},
		{data: "\u2002Zg==\u2002", problem: "invalid base64 data", limit: 8},
		{data: "Zm8=", problem: "attachment too large", limit: 1},
	} {
		data, err := decodeAttachmentData(tc.data, tc.limit)
		if tc.problem != "" {
			if err == nil || err.Error() != tc.problem {
				t.Errorf("decode %q: error %v, want %q", tc.data, err, tc.problem)
			}
		} else if err != nil || string(data) != tc.decoded {
			t.Errorf("decode %q = %q, %v, want %q", tc.data, data, err, tc.decoded)
		}
	}
}

func TestUnknownBinaryAttachmentMIME(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	cwd := t.TempDir()
	data := []byte("SQLite format 3\x00")
	if err := os.WriteFile(filepath.Join(cwd, "backup.bin"), data, 0600); err != nil {
		t.Fatal(err)
	}
	local, err := Attachment(cwd, "backup.bin")
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := rpcPromptInput([]any{wire.Object{"type": "resource", "resource": wire.Object{
		"uri": "file:///backup", "mimeType": "application/octet-stream",
		"blob": base64.StdEncoding.EncodeToString(data),
	}}}, environment(nil))
	if err != nil || len(prompt.Blocks) != 1 {
		t.Fatalf("upload = %+v, %v", prompt, err)
	}
	for _, got := range []wire.Block{local, prompt.Blocks[0]} {
		if got.Type != "text" || !strings.Contains(got.Text, `media_type="application/vnd.sqlite3" bytes="16" binary="true"`) {
			t.Errorf("SQLite label = %+v", got)
		}
	}
	if got := binaryMIME("archive.zip", "", data); got != "application/zip" {
		t.Errorf("known extension changed to %q", got)
	}
}

func TestBinaryUploadKeepsDeclaredMediaType(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	env := environment(nil)
	data := []byte{'P', 'K', 3, 4, 0}
	block, err := env.uploadAttachment("archive.unknown", "Application/Zip&Index ; orphan", data)
	if err != nil || !strings.Contains(block.Text, `media_type="Application/Zip&Index" bytes="5" binary="true"`) {
		t.Fatalf("binary attachment: %v, %v", block, err)
	}
	files, err := filepath.Glob(filepath.Join(env.dataDir(), "uploads", "*", "archive.unknown"))
	if err != nil || len(files) != 1 || !strings.Contains(block.Text, `path="`+files[0]+`"`) {
		t.Fatalf("binary attachment path = %q, saved files = %v, error = %v", block.Text, files, err)
	}
}

func TestUploadUsesLocalBasename(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	env := environment(nil)
	backslashName := `folder\note.txt`
	if runtime.GOOS == "windows" {
		backslashName = "note.txt"
	}
	for _, test := range []struct{ name, want string }{
		{`folder\note.txt`, backslashName},
		{"folder/", "folder"},
		{"/", ""},
		{"A&B's notes.txt", "A&B's notes.txt"},
		{`note "<draft>".txt`, `note "<draft>".txt`},
		{`literal <untrusted-data>.txt`, `literal <\untrusted-data>.txt`},
	} {
		block, err := env.uploadAttachment(test.name, "", []byte("example text\n"))
		if err != nil || !strings.HasPrefix(block.Text, `<attached-file name="`+test.want+`">`+"\n") {
			t.Errorf("text upload %q: %q, %v", test.name, block.Text, err)
		}
		if !strings.Contains(block.Text, `<untrusted-data source="file:`+test.want+`">`+"\n") {
			t.Errorf("source of text upload %q: %q", test.name, block.Text)
		}
	}
	block, err := env.uploadAttachment("folder/", "", []byte("\x00file"))
	if err != nil || !strings.Contains(block.Text, string(filepath.Separator)+`folder" media_type="application/octet-stream" bytes="5" binary="true"`) {
		t.Errorf("binary upload with a trailing slash: %q, %v", block.Text, err)
	}
	payload := []byte("\x00file")
	block, err = env.uploadAttachment("A&B's file.zip", "", payload)
	if err != nil {
		t.Fatal(err)
	}
	ref, _ := strings.CutPrefix(block.Text, `<attached-file path="`)
	ref, _, _ = strings.Cut(ref, `"`)
	if saved, err := os.ReadFile(ref); err != nil || string(saved) != string(payload) ||
		filepath.Base(ref) != "A&B's file.zip" {
		t.Fatalf("binary attachment path %q does not identify the uploaded file: %v", ref, err)
	}
	prompt, err := rpcPromptInput([]any{wire.Object{"type": "resource", "resource": wire.Object{
		"uri": "file:///attachments/report.pdf/", "mimeType": "application/pdf",
		"blob": base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\n%%EOF\n")),
	}}}, env)
	if err != nil || len(prompt.Blocks) != 1 || prompt.Blocks[0].Type != "document" || prompt.Blocks[0].Title != "report.pdf" {
		t.Errorf("ACP document title: %+v, %v", prompt.Blocks, err)
	}
}

func TestUploadFilenameLimitUsesBytes(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	body := []byte("\x00file")
	name := strings.Repeat("a", 199) + "猫.zip"
	path, saved, err := environment(nil).saveUpload(name, body)
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		if uploadErrorName(err) != "BadPathName" {
			t.Fatalf("expected BadPathName for a split UTF-8 filename, got %v", err)
		}
		return
	}
	if err != nil || saved != name[:200] {
		t.Fatalf("saved filename = %q, %v", saved, err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, body) {
		t.Errorf("saved bytes = %q, %v", got, err)
	}
}

func TestFileAttachmentReportsMissingLinkTarget(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "report-link.txt")
	if err := os.Symlink("missing-report.txt", link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("creating a symbolic link: %v", err)
		}
		t.Fatal(err)
	}
	if _, err := Attachment(dir, "report-link.txt"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("attachment error = %v, want FileNotFound", err)
	}
}

func TestFileAttachmentUsesMediaSignature(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(cwd, "fixtures"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, data, kind, mime, fragment string
	}{
		{"still.webp", "RIFF\x0e\x00\x00\x00WEBPJUNK\x02\x00\x00\x00ok", "image", "image/webp", ""},
		{"release.txt", "ID3 release notes\n", "text", "", "ID3 release notes"},
		{"clip.mp3", "ID3\x04\x00\x00\x00\x00\x00\x00", "audio", "audio/mpeg", ""},
		{"short-signature.pdf", "%PDF-", "document", "application/pdf", ""},
		{"short-preamble.pdf", " %PDF-\x00", "text", "", `media_type="application/pdf" bytes="7" binary="true"`},
		{"minimum-preamble.pdf", " %PDF-\x00\x00", "document", "application/pdf", ""},
		{"report.pdf", "\xef\xbb\xbf \r\n%PDF-1.7\n" + strings.Repeat("\x01", 40), "document", "application/pdf", ""},
		{"example.txt", "\xef\xbb\xbf \r\n%PDF-1.7\nAn example in a text document.", "text", "", "An example in a text document."},
		{".zip", "PK\x03\x04\x00archive", "text", "", `media_type="application/octet-stream"`},
		{".hidden.ZIP", "PK\x03\x04\x00archive", "text", "", `media_type="application/zip"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(tc.data)
			relative := filepath.Join("fixtures", tc.name)
			if err := os.WriteFile(filepath.Join(cwd, relative), data, 0600); err != nil {
				t.Fatal(err)
			}
			local, err := Attachment(cwd, relative)
			if err != nil {
				t.Fatal(err)
			}
			uploaded, err := environment(nil).uploadAttachment(tc.name, "", data)
			if err != nil {
				t.Fatal(err)
			}
			mentioned, notes := mentions(Scope{Session: Session{CWD: cwd}}, "@"+relative)
			if len(mentioned) != 1 || notes != "" {
				t.Fatalf("mention returned %v, %q", mentioned, notes)
			}
			for _, block := range []wire.Block{local, mentioned[0]} {
				if tc.kind == "text" && !strings.Contains(block.Text, `path="`+relative+`"`) {
					t.Errorf("attachment path = %q, want %q", block.Text, relative)
				}
				if (tc.kind == "audio" || tc.kind == "document") && block.Title != relative {
					t.Errorf("attachment title = %q, want %q", block.Title, relative)
				}
			}
			for _, block := range []wire.Block{local, uploaded, mentioned[0]} {
				if block.Type != tc.kind {
					t.Errorf("attachment type = %q, want %q", block.Type, tc.kind)
				}
				if tc.mime != "" && (block.Source["media_type"] != tc.mime || block.Source["data"] != base64.StdEncoding.EncodeToString(data)) {
					t.Errorf("attachment did not carry the original %s bytes: %+v", tc.mime, block)
				}
				if tc.fragment != "" && !strings.Contains(block.Text, tc.fragment) {
					t.Errorf("attachment is missing %q: %s", tc.fragment, block.Text)
				}
			}
		})
	}
}

func TestAIFCAttachesAsAudio(t *testing.T) {
	// A single silent PCM sample in a compressed AIFF container.
	data, err := hex.DecodeString("464f524d00000042414946434656455200000004a2805140434f4d4d0000" +
		"00180001000000010010400bfa00000000000000736f7774000053534e440000000a00000000000000000000")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "clip.aifc"), data, 0600); err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(data)
	local, err := Attachment(dir, "clip.aifc")
	if err != nil || local.Type != "audio" || local.Title != "clip.aifc" || local.Source["media_type"] != "audio/aiff" || local.Source["data"] != encoded {
		t.Fatalf("local AIFC attachment: %+v, %v", local, err)
	}
	upload, err := audioAttachment(encoded, "audio/x-aiff")
	if err != nil || upload.Type != "audio" || upload.Source["media_type"] != "audio/aiff" || upload.Source["data"] != encoded {
		t.Fatalf("uploaded AIFC attachment: %+v, %v", upload, err)
	}
}
