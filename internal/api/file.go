package api

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
)

// MaxFileBytes is the largest file an operation returns: files travel in
// one response (base64 in JSON and MCP), so bigger ones are refused.
const MaxFileBytes = 50 << 20

// File is the output of an operation that returns a file. Over HTTP it is
// served as the file itself (Content-Type MIMEType); MCP clients get it as
// image, audio or embedded resource content; in-process callers and the
// JSON form get Data as base64.
type File struct {
	FileInfo
	Data []byte `json:"data" jsonschema:"The file's bytes, base64."`
}

// FileInfo describes a File: the structured output MCP clients get next to
// the file's content.
type FileInfo struct {
	Name      string `json:"name" jsonschema:"File name."`
	MIMEType  string `json:"mime_type" jsonschema:"MIME type, e.g. image/jpeg."`
	SizeBytes int64  `json:"size_bytes" jsonschema:"Size in bytes."`
}

// FileInfoSchema is the output schema of a file operation for MCP.
var FileInfoSchema = Schema[FileInfo](nil)

// CheckFileSize returns a precondition error when a file of size bytes is
// over MaxFileBytes; where says where the user can open it instead, e.g.
// "in Telegram".
func CheckFileSize(size int64, where string) error {
	if size > MaxFileBytes {
		return Precondition("the file is %d MB, over the %d MB Middlebird returns in one response; open it %s", size>>20, MaxFileBytes>>20, where)
	}
	return nil
}

// NewFile returns data as a File, or a precondition error when it is over
// MaxFileBytes. An empty mimeType becomes application/octet-stream.
func NewFile(name, mimeType string, data []byte) (File, error) {
	if err := CheckFileSize(int64(len(data)), "on its network"); err != nil {
		return File{}, err
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	return File{FileInfo: FileInfo{Name: name, MIMEType: mimeType, SizeBytes: int64(len(data))}, Data: data}, nil
}

// Summary is a one-line description of the file, its text rendering.
func (f File) Summary() string {
	return fmt.Sprintf("%s (%s, %d bytes)", f.Name, f.MIMEType, f.SizeBytes)
}

// IsFile reports whether an operation returns a File.
func (o Operation) IsFile() bool { return o.OutType == reflect.TypeFor[File]() }

// FileOf decodes an operation's JSON output as a File.
func FileOf(out json.RawMessage) (File, error) {
	var f File
	err := json.Unmarshal(out, &f)
	return f, err
}

// MediaClass is the first part of a MIME type: image, audio, video, …
func (f File) MediaClass() string {
	class, _, _ := strings.Cut(f.MIMEType, "/")
	return class
}

// FileName names a file base plus the extension its MIME type suggests:
// image/jpeg gives base.jpeg, audio/x-m4a base.m4a.
func FileName(base, mimeType string) string {
	if _, sub, ok := strings.Cut(mimeType, "/"); ok {
		return base + "." + strings.TrimPrefix(strings.TrimSpace(strings.Split(sub, ";")[0]), "x-")
	}
	return base
}
