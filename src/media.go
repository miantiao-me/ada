package ada

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/gabriel-vasile/mimetype"
	"github.com/miantiao-me/ada/src/wire"
)

const maxImageBytes = 5 << 20
const maxImageSide = 8000
const maxMediaFileBytes = 20 << 20
const maxUploadBytes = 32 << 20
const mediaProbeBytes = 8 << 10

var errAttachmentTooLarge = errors.New("attachment too large")
var errAttachmentBase64 = errors.New("invalid base64 data")
var errImageFormat = errors.New("not a PNG, JPEG, GIF or WebP image")
var errImageTooLarge = errors.New("image is larger than 5 MB")
var errAudioFormat = errors.New("not a WAV, MP3, OGG, FLAC, M4A, AAC or AIFF audio file")

func Image(data []byte) (wire.Block, error) {
	return inlineImage(data, "")
}

// SniffImage reports the media type of a supported image from its signature.
func SniffImage(data []byte) string {
	kind := attachmentType(data)
	if nativeAttachmentType(kind) == "image" {
		return kind
	}
	return ""
}

func inlineImage(data []byte, declared string) (wire.Block, error) {
	if len(data) > maxImageBytes {
		return wire.Block{}, errImageTooLarge
	}
	kind := SniffImage(data)
	if kind == "" {
		return wire.Block{}, errImageFormat
	}
	if mt := declaredAttachmentType(declared); mt != "" && mt != kind {
		return wire.Block{}, errImageFormat
	}
	if width, height, ok := imageDimensions(kind, data); ok && (width > maxImageSide || height > maxImageSide) {
		return wire.Block{}, errors.New("image is larger than 8000x8000 pixels")
	}
	return wire.Block{Type: "image", Source: wire.Object{"type": "base64", "media_type": kind, "data": base64.StdEncoding.EncodeToString(data)}}, nil
}

func imageDimensions(kind string, data []byte) (width, height int, ok bool) {
	// Detect size from the header even if a full image decoder cannot read the file.
	switch kind {
	case "image/png":
		if len(data) >= 24 {
			return int(binary.BigEndian.Uint32(data[16:20])), int(binary.BigEndian.Uint32(data[20:24])), true
		}
	case "image/gif":
		if len(data) >= 10 {
			return int(binary.LittleEndian.Uint16(data[6:8])), int(binary.LittleEndian.Uint16(data[8:10])), true
		}
	case "image/jpeg":
		return jpegDimensions(data)
	case "image/webp":
		return webpDimensions(data)
	}
	return 0, 0, false
}

func jpegDimensions(data []byte) (width, height int, ok bool) {
	for offset := 2; offset+4 <= len(data); {
		if data[offset] != 0xff {
			break
		}
		marker := data[offset+1]
		switch {
		case marker == 0xff:
			offset++
			continue
		case marker == 0xd8 || marker == 0x01 || marker >= 0xd0 && marker <= 0xd7:
			offset += 2
			continue
		case marker >= 0xc0 && marker <= 0xcf && marker != 0xc4 && marker != 0xc8 && marker != 0xcc:
			if offset+9 <= len(data) {
				return int(binary.BigEndian.Uint16(data[offset+7 : offset+9])), int(binary.BigEndian.Uint16(data[offset+5 : offset+7])), true
			}
			return 0, 0, false
		}
		size := int(binary.BigEndian.Uint16(data[offset+2 : offset+4]))
		if size < 2 {
			break
		}
		offset += 2 + size
	}
	return 0, 0, false
}

func webpDimensions(data []byte) (width, height int, ok bool) {
	if len(data) < 30 {
		return 0, 0, false
	}
	// WebP packs canvas and frame dimensions differently in each chunk format.
	switch string(data[12:16]) {
	case "VP8X":
		width = 1 + (int(data[24]) | int(data[25])<<8 | int(data[26])<<16)
		height = 1 + (int(data[27]) | int(data[28])<<8 | int(data[29])<<16)
	case "VP8 ":
		width = int(binary.LittleEndian.Uint16(data[26:28]) & 0x3fff)
		height = int(binary.LittleEndian.Uint16(data[28:30]) & 0x3fff)
	case "VP8L":
		size := binary.LittleEndian.Uint32(data[21:25])
		width = 1 + int(size&0x3fff)
		height = 1 + int(size>>14&0x3fff)
	default:
		return 0, 0, false
	}
	return width, height, true
}

func ImageFile(path string) (wire.Block, error) {
	return ImageFileAt("", path)
}

func ImageFileAt(cwd, path string) (wire.Block, error) {
	b, err := readFileLimited(HostWorkspacePath(cwd, path), maxImageBytes)
	if err != nil {
		return wire.Block{}, fmt.Errorf("cannot read image %s", path)
	}
	block, err := Image(b)
	if err != nil {
		return wire.Block{}, fmt.Errorf("%s: %w", path, err)
	}
	return block, nil
}

// PastedImages applies the same read policy as @ mentions. Only validated
// images may be attached. Keep terminal upload paths out of the prompt.
func (c Config) PastedImages(cwd string, paths []string) ([]wire.Block, error) {
	if len(paths) > maxMentions {
		return nil, fmt.Errorf("at most %d pasted images per prompt", maxMentions)
	}
	var blocks []wire.Block
	for i, raw := range paths {
		// Match the terminal's os.Stat on the original path. On Unix a link
		// changes which directory a following ".." names.
		spelling := c.env.filePathSpelling(cwd, raw)
		if runtime.GOOS == "windows" {
			spelling = filepath.Clean(spelling)
		}
		path, err := ResolveExistingPath(spelling)
		if err != nil {
			return nil, fmt.Errorf("cannot find pasted image %d", i+1)
		}
		path = canonicalFileSpelling(path)
		if reason := c.attachmentDenial(cwd, raw, path); reason != "" {
			return nil, fmt.Errorf("pasted image %d not attached (%s)", i+1, reason)
		}
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("pasted image %d is not a regular file", i+1)
		}
		data, err := readFileLimited(path, maxImageBytes)
		if errors.Is(err, errFileTooBig) {
			return nil, errImageTooLarge
		}
		if err != nil {
			return nil, fmt.Errorf("cannot read pasted image %d", i+1)
		}
		block, err := Image(data)
		if err != nil {
			return nil, fmt.Errorf("pasted image %d: %w", i+1, err)
		}
		blocks = append(blocks, block)
	}
	return blocks, nil
}

func Attachment(cwd, path string) (wire.Block, error) {
	path, err := ResolvePath(cwd, path)
	if err != nil {
		if _, missing := errors.AsType[danglingSymlinkError](err); missing {
			return wire.Block{}, os.ErrNotExist
		}
		return wire.Block{}, err
	}
	if environment(nil).protectedWorkspacePath(cwd, path) {
		return wire.Block{}, errors.New("attachment is protected")
	}
	info, err := os.Stat(path)
	if err != nil {
		return wire.Block{}, err
	}
	name := localAttachmentPath(cwd, path)
	if info.IsDir() {
		r := environment(nil).readPath(cwd, path, path)
		if r.IsError {
			return wire.Block{}, os.ErrPermission
		}
		return textAttachment("path", name, r.Content, 0, 0), nil
	}
	if !info.Mode().IsRegular() {
		return wire.Block{}, errors.New("attachment must be a regular file or directory")
	}
	if info.Size() > maxMediaFileBytes {
		return binaryAttachment(name, "", info.Size()), nil
	}
	b, err := readFileLimited(path, maxMediaFileBytes-1)
	if err != nil {
		if errors.Is(err, errFileTooBig) {
			return wire.Block{}, errStreamTooLong
		}
		return wire.Block{}, err
	}
	kind := attachmentType(b)
	if nativeAttachmentType(kind) != "" {
		block, err := AttachmentBytes(name, kind, b)
		if err == nil {
			return block, nil
		}
		return binaryAttachment(name, kind, int64(len(b))), nil
	}
	if len(b) <= maxAttachedText && attachmentText(b) {
		r := (Scope{}).readFilePage(context.Background(), bytes.NewReader(b), int64(len(b)), path, 0, 0, maxToolOutput)
		if r.IsError {
			return wire.Block{}, errors.New(r.Content)
		}
		return textAttachment("path", name, r.Content, 0, 0), nil
	}
	return binaryAttachment(name, binaryMIME(name, "", b), int64(len(b))), nil
}

func nativeAttachmentType(kind string) string {
	switch kind {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return "image"
	case "application/pdf":
		return "document"
	case "audio/wav", "audio/mpeg", "audio/ogg", "audio/flac", "audio/mp4", "audio/aac", "audio/aiff":
		return "audio"
	}
	return ""
}

func AttachmentBytes(name, kind string, b []byte) (wire.Block, error) {
	if len(b) > maxUploadBytes {
		return wire.Block{}, errors.New("file is larger than 32 MB")
	}
	sniffed := attachmentType(b)
	media := nativeAttachmentType(sniffed)
	if media == "image" {
		return Image(b)
	}
	if strings.HasPrefix(kind, "audio/") && media != "audio" {
		return wire.Block{}, errAudioFormat
	}
	if media != "" {
		if len(b) > maxMediaFileBytes {
			return wire.Block{}, errors.New("file is larger than 20 MB")
		}
		return wire.Block{Type: media, Title: name, Source: wire.Object{"type": "base64", "media_type": sniffed, "data": base64.StdEncoding.EncodeToString(b)}}, nil
	}
	if strings.HasPrefix(kind, "image/") {
		return wire.Block{}, errors.New("invalid or unsupported image attachment")
	}
	if kind == "" {
		kind = sniffed
	}
	if bytes.IndexByte(b, 0) >= 0 || !utf8.Valid(b) {
		kind = binaryMIME(name, kind, b)
		text := fmt.Sprintf("<attachment path=\"%s\" media_type=\"%s\" binary=\"true\" bytes=\"%d\">\n%s\n</attachment>", name, kind, len(b), base64.StdEncoding.EncodeToString(b))
		return wire.Block{Type: "text", Text: taint("file", text)}, nil
	}
	text := fmt.Sprintf("<attached-file path=\"%s\">\n%s\n</attached-file>", name, string(b))
	return wire.Block{Type: "text", Text: taint("file", text)}, nil
}

func decodeAttachmentData(encoded string, limit int) ([]byte, error) {
	encoded = strings.Trim(encoded, " \t\r\n")
	padding := min(2, len(encoded)-len(strings.TrimRight(encoded, "=")))
	if base64.StdEncoding.DecodedLen(len(encoded))-padding > limit {
		return nil, errAttachmentTooLarge
	}
	// Go's strict decoder still skips newlines inside the encoded data.
	if strings.ContainsAny(encoded, "\r\n") {
		return nil, errAttachmentBase64
	}
	data, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return nil, errAttachmentBase64
	}
	return data, nil
}

func imageAttachment(encoded, declared string) (wire.Block, error) {
	data, err := decodeAttachmentData(encoded, maxImageBytes)
	if errors.Is(err, errAttachmentTooLarge) {
		return wire.Block{}, errImageTooLarge
	}
	if err != nil {
		return wire.Block{}, errImageFormat
	}
	return inlineImage(data, declared)
}

func audioAttachment(encoded, declared string) (wire.Block, error) {
	data, err := decodeAttachmentData(encoded, maxMediaFileBytes)
	if errors.Is(err, errAttachmentTooLarge) {
		return wire.Block{}, errors.New("file is larger than 20 MB")
	}
	if err != nil {
		return wire.Block{}, errAudioFormat
	}
	kind := attachmentType(data)
	if nativeAttachmentType(kind) != "audio" || declared != "" && declaredAttachmentType(declared) != kind {
		return wire.Block{}, errAudioFormat
	}
	return AttachmentBytes("", kind, data)
}

func mediaTypeEssence(value string) string {
	kind, _, _ := strings.Cut(value, ";")
	return strings.Trim(kind, " \t\r\n")
}

func declaredAttachmentType(value string) string {
	kind := strings.ToLower(mediaTypeEssence(value))
	switch kind {
	case "image/jpg":
		return "image/jpeg"
	case "audio/x-wav", "audio/wave":
		return "audio/wav"
	case "audio/mp3":
		return "audio/mpeg"
	case "audio/opus":
		return "audio/ogg"
	case "audio/x-flac":
		return "audio/flac"
	case "audio/m4a", "audio/x-m4a":
		return "audio/mp4"
	case "audio/x-aiff":
		return "audio/aiff"
	}
	if nativeAttachmentType(kind) != "" {
		return kind
	}
	return ""
}

func binaryAttachment(path, kind string, size int64) wire.Block {
	if kind == "" {
		kind = attachmentMIME(path)
	}
	return wire.Block{Type: "text", Text: fmt.Sprintf("<attached-file path=\"%s\" media_type=\"%s\" bytes=\"%d\" binary=\"true\" />",
		taintEscapes.Replace(path), taintEscapes.Replace(kind), size)}
}

// Only refine the label of an already classified binary attachment. Never
// reopen a file or promote a detector guess to a native media block.
func binaryMIME(name, kind string, data []byte) string {
	if kind == "" {
		kind = attachmentMIME(name)
	}
	if !strings.EqualFold(kind, "application/octet-stream") || filepath.Ext(name) == filepath.Base(name) {
		return kind
	}
	detected := mediaTypeEssence(mimetype.Detect(data[:min(len(data), mediaProbeBytes)]).String())
	if nativeAttachmentType(detected) != "" || strings.HasPrefix(detected, "text/") {
		return kind
	}
	return detected
}

func attachmentMIME(name string) string {
	ext := filepath.Ext(name)
	if ext != filepath.Base(name) {
		if kind := attachmentTypes[ASCIILower(ext)]; kind != "" {
			return kind
		}
	}
	return "application/octet-stream"
}

var attachmentTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp",
	".svg": "image/svg+xml", ".bmp": "image/bmp", ".ico": "image/x-icon", ".avif": "image/avif", ".heic": "image/heic",
	".pdf": "application/pdf", ".wav": "audio/wav", ".mp3": "audio/mpeg", ".ogg": "audio/ogg", ".opus": "audio/ogg",
	".flac": "audio/flac", ".m4a": "audio/mp4", ".aac": "audio/aac", ".aif": "audio/aiff", ".aiff": "audio/aiff",
	".mp4": "video/mp4", ".mov": "video/quicktime", ".webm": "video/webm", ".mkv": "video/x-matroska", ".avi": "video/x-msvideo",
	".zip": "application/zip", ".gz": "application/gzip", ".tar": "application/x-tar", ".7z": "application/x-7z-compressed",
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".csv":  "text/csv", ".json": "application/json", ".xml": "application/xml", ".html": "text/html", ".htm": "text/html",
	".md": "text/markdown", ".txt": "text/plain", ".sqlite": "application/vnd.sqlite3", ".db": "application/vnd.sqlite3",
	".wasm": "application/wasm", ".parquet": "application/vnd.apache.parquet",
}

func attachmentText(data []byte) bool {
	sample := data[:min(len(data), mediaProbeBytes)]
	if len(sample) < len(data) {
		// Detect a split rune from the sample itself. Bytes past it may be invalid.
		cut := len(sample)
		for back := 0; back < 4 && !utf8.RuneStart(sample[cut-1]); back++ {
			cut--
		}
		if lead := sample[cut-1]; lead >= 0xc0 {
			width := 2
			if lead >= 0xf0 {
				width = 4
			} else if lead >= 0xe0 {
				width = 3
			}
			if len(sample)-cut+1 < width {
				sample = sample[:cut-1]
			}
		}
	}
	if !utf8.Valid(sample) || bytes.IndexByte(sample, 0) >= 0 {
		return false
	}
	controls := 0
	for _, b := range sample {
		if b < 9 || b > 13 && b < 32 {
			controls++
		}
	}
	return controls*10 <= len(sample)*3
}

func (env environment) uploadAttachment(name, declared string, data []byte) (wire.Block, error) {
	if len(data) > maxUploadBytes {
		return wire.Block{}, errors.New("file is larger than 32 MB")
	}
	kind := attachmentType(data)
	if nativeAttachmentType(kind) != "" {
		if b, err := AttachmentBytes(name, kind, data); err == nil {
			return b, nil
		}
	}
	if name == "" {
		name = "file"
	} else {
		name = attachmentFilename(name)
	}
	if len(data) <= maxAttachedText && attachmentText(data) {
		return textAttachment("name", name, string(data), 0, 0), nil
	}
	path, _, err := env.saveUpload(name, data)
	if err != nil {
		if reason := uploadErrorName(err); reason != "" {
			return wire.Block{}, fmt.Errorf("cannot save upload (%s)", reason)
		}
		return wire.Block{}, errors.New("cannot save upload")
	}
	if nativeAttachmentType(kind) == "" {
		kind = binaryMIME(name, mediaTypeEssence(declared), data)
	}
	return binaryAttachment(path, kind, int64(len(data))), nil
}

func attachmentFilename(path string) string {
	if path == "" {
		return ""
	}
	name := filepath.Base(path)
	if name == string(filepath.Separator) {
		return ""
	}
	return name
}

func (env environment) saveUpload(name string, data []byte) (string, string, error) {
	base := name[strings.LastIndexAny(name, "/\\")+1:]
	var clean strings.Builder
	for i := range len(base) {
		if b := base[i]; b >= 0x20 && b != 0x7f && b != ':' {
			clean.WriteByte(b)
		}
	}
	name = strings.Trim(clean.String(), " .")
	if name == "" {
		name = "file"
	}
	name = name[:min(len(name), 200)]
	if runtime.GOOS == "windows" && !utf8.ValidString(name) {
		return "", "", syscall.EILSEQ
	}
	var id [8]byte
	rand.Read(id[:])
	path := filepath.Join(env.dataDir(), "uploads", hex.EncodeToString(id[:]), name)
	return path, name, atomicWrite(path, data, 0600)
}

func uploadErrorName(err error) string {
	switch {
	case errors.Is(err, syscall.EILSEQ):
		return "BadPathName"
	case errors.Is(err, syscall.ENOTDIR):
		return "NotDir"
	case errors.Is(err, os.ErrNotExist):
		return "FileNotFound"
	case errors.Is(err, os.ErrPermission):
		return "AccessDenied"
	case errors.Is(err, syscall.EROFS):
		return "ReadOnlyFileSystem"
	case errors.Is(err, syscall.ENOSPC):
		return "NoSpaceLeft"
	default:
		return ""
	}
}

func attachmentType(data []byte) string {
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp"
	}
	kind := http.DetectContentType(data)
	// DetectContentType accepts any text starting with ID3 as MP3.
	if kind == "audio/mpeg" && (len(data) < 4 || data[3] < 2 || data[3] > 4) {
		return "application/octet-stream"
	}
	if kind == "audio/wave" {
		return "audio/wav"
	}
	if len(data) >= 12 && string(data[:4]) == "FORM" && string(data[8:12]) == "AIFC" {
		return "audio/aiff"
	}
	if kind == "application/ogg" {
		if len(data) >= 35 && string(data[28:35]) == "\x80theora" {
			return "video/ogg"
		}
		return "audio/ogg"
	}
	if bytes.HasPrefix(data, []byte("fLaC")) {
		return "audio/flac"
	}
	if len(data) >= 3 && data[0] == 0xff {
		if data[1]&0xf6 == 0xf0 {
			return "audio/aac"
		}
		layer := data[1] >> 1 & 3
		if data[1]&0xe0 == 0xe0 && data[1]>>3&3 != 1 && (layer == 1 || layer == 2) && data[2]>>4 != 15 && data[2]>>2&3 != 3 {
			return "audio/mpeg"
		}
	}
	if len(data) >= 12 && string(data[4:8]) == "ftyp" {
		brand := string(data[8:12])
		if brand == "M4A " || brand == "M4B " {
			return "audio/mp4"
		}
		end := min(int(binary.BigEndian.Uint32(data[:4])), len(data))
		if brand != "qt  " && brand != "avif" && brand != "heic" {
			for i := 16; i+4 <= end; i += 4 {
				if b := string(data[i : i+4]); b == "M4A " || b == "M4B " {
					return "audio/mp4"
				}
			}
		}
	}
	if i := bytes.Index(data[:min(len(data), 1024)], []byte("%PDF-")); len(data) >= 8 && i > 0 {
		prefix := bytes.TrimPrefix(data[:i], []byte("\xef\xbb\xbf"))
		if len(bytes.Trim(prefix, " \t\r\n\v\f")) == 0 && !attachmentText(data) {
			return "application/pdf"
		}
	}
	return kind
}

func readMedia(r *bufio.Reader, size int64, label string) (ToolResult, bool) {
	header, err := r.Peek(mediaProbeBytes)
	if err != nil && err != io.EOF {
		return fileError("read", label, err), true
	}
	kind := attachmentType(header)
	media := nativeAttachmentType(kind)
	if media == "" {
		if bytes.IndexByte(header, 0) >= 0 {
			return failure(fmt.Errorf("%s looks like a binary file (%d bytes); not shown", label, size)), true
		}
		return ToolResult{}, false
	}
	maxBytes := maxMediaFileBytes
	if media == "image" {
		maxBytes = maxImageBytes
	}
	if size > int64(maxBytes) {
		// The Ada read tool uses the same diagnostic for all oversized media.
		return failure(fmt.Errorf("cannot show %s: %w", label, errImageTooLarge)), true
	}
	if size == int64(maxBytes) {
		return fileError("read", label, errStreamTooLong), true
	}
	data, err := io.ReadAll(io.LimitReader(r, int64(maxBytes)))
	if err != nil {
		return fileError("read", label, err), true
	}
	if len(data) == maxBytes {
		return fileError("read", label, errStreamTooLong), true
	}
	b, err := AttachmentBytes(filepath.Base(label), kind, data)
	if err != nil {
		return failure(fmt.Errorf("cannot show %s: %w", label, err)), true
	}
	if b.Type != media {
		return failure(fmt.Errorf("cannot show %s: invalid %s", label, media)), true
	}
	dimensions := ""
	if media == "image" {
		if width, height, ok := imageDimensions(kind, data); ok {
			dimensions = fmt.Sprintf(", %dx%d", width, height)
		}
	}
	return ToolResult{
		Content: fmt.Sprintf("[%s %s %s, %d bytes%s]", kind, media, label, len(data), dimensions),
		Media:   []wire.Block{b},
	}, true
}
