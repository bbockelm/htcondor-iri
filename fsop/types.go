// Package fsop implements the IRI filesystem operations. Each operation runs
// as the requesting user inside a local-universe task job: the job executes
// `htcondor-iri fsop <op>`, which reads request.json from its working
// directory, performs the operation beneath a configured root with os.Root,
// and writes result.json. The server returns result.json unchanged as the
// IRI task result, so the result types here mirror the IRI reference
// implementation's response models field for field.
package fsop

import (
	"encoding/json"
	"fmt"
	"io"
)

// Op names a filesystem operation. The values are the IRI operation ids.
type Op string

const (
	OpLs       Op = "ls"
	OpStat     Op = "stat"
	OpHead     Op = "head"
	OpTail     Op = "tail"
	OpView     Op = "view"
	OpChecksum Op = "checksum"
	OpFile     Op = "file"
	OpMkdir    Op = "mkdir"
	OpRm       Op = "rm"
	OpMv       Op = "mv"
	OpCp       Op = "cp"
	OpSymlink  Op = "symlink"
	OpChmod    Op = "chmod"
	OpChown    Op = "chown"
	OpCompress Op = "compress"
	OpExtract  Op = "extract"
	OpUpload   Op = "upload"
	OpDownload Op = "download"
)

// Ops lists every operation, in the order the IRI specification lists them.
var Ops = []Op{
	OpLs, OpStat, OpHead, OpTail, OpView, OpChecksum, OpFile, OpMkdir, OpRm,
	OpMv, OpCp, OpSymlink, OpChmod, OpChown, OpCompress, OpExtract, OpUpload,
	OpDownload,
}

// Valid reports whether o names a known operation.
func (o Op) Valid() bool {
	for _, k := range Ops {
		if o == k {
			return true
		}
	}
	return false
}

// File names the task job uses for its input and output, relative to the
// job's working directory.
const (
	RequestFile = "request.json"
	ResultFile  = "result.json"
	// UploadFile holds the raw bytes of an upload. The server spools it
	// beside request.json.
	UploadFile = "upload.bin"
)

// DefaultSizeLimit is the IRI specification's limit for view, download and
// upload (5242880 bytes). It applies to any limit left at zero.
const DefaultSizeLimit int64 = 5 * 1024 * 1024

// MaxResultSize bounds result.json. The server reads a task's result by
// fetching the job's whole spool, which it caps at MaxResultSize plus
// room for the job's other files (backend/tasks), so a result over this
// could never be read.
const MaxResultSize int64 = 60 << 20

// resultWrapper is the room in result.json for everything around the
// content: keys, positions, an error message.
const resultWrapper int64 = 64 << 10

// MaxContentLimit is the largest view, head or tail limit whose result
// fits MaxResultSize. The content is a JSON string, in which a byte that
// is not valid UTF-8, a control character, or one of < > & is written as
// a six-byte \uXXXX escape.
const MaxContentLimit = (MaxResultSize - resultWrapper) / 6

// MaxDownloadLimit is the largest download limit whose result fits
// MaxResultSize. The content is standard base64, 4 bytes for every 3.
const MaxDownloadLimit = (MaxResultSize - resultWrapper) / 4 * 3

// DefaultLsEntries bounds the entries one ls returns when Limits.LsEntries
// is zero.
const DefaultLsEntries = 100000

// GzipCompression is the only compression compress and extract accept.
const (
	GzipCompression = "urn:doe-iri:compression:gzip"
	NoCompression   = "urn:doe-iri:compression:none"
)

// Limits bounds the data an operation reads or writes. A zero field takes
// its default.
type Limits struct {
	// View, Head, Tail and Download bound the bytes returned.
	View     int64 `json:"view,omitempty"`
	Head     int64 `json:"head,omitempty"`
	Tail     int64 `json:"tail,omitempty"`
	Download int64 `json:"download,omitempty"`
	// Upload bounds the bytes written by upload.
	Upload int64 `json:"upload,omitempty"`
	// LsEntries bounds the entries ls returns.
	LsEntries int `json:"ls_entries,omitempty"`
}

func orDefault(v int64) int64 {
	if v <= 0 {
		return DefaultSizeLimit
	}
	return v
}

// Check reports a limit whose results could exceed MaxResultSize, naming
// it (view, head, tail or download). Zero fields take their defaults,
// which fit.
func (l Limits) Check() error {
	for _, c := range []struct {
		name     string
		v, limit int64
	}{
		{"view", l.View, MaxContentLimit},
		{"head", l.Head, MaxContentLimit},
		{"tail", l.Tail, MaxContentLimit},
		{"download", l.Download, MaxDownloadLimit},
	} {
		if c.v > c.limit {
			return fmt.Errorf("the %s limit of %d bytes is over %d, the most whose result fits the %d bytes a task result may take", c.name, c.v, c.limit, MaxResultSize)
		}
	}
	return nil
}

func (l Limits) view() int64     { return orDefault(l.View) }
func (l Limits) head() int64     { return orDefault(l.Head) }
func (l Limits) tail() int64     { return orDefault(l.Tail) }
func (l Limits) download() int64 { return orDefault(l.Download) }
func (l Limits) upload() int64   { return orDefault(l.Upload) }
func (l Limits) lsEntries() int {
	if l.LsEntries <= 0 {
		return DefaultLsEntries
	}
	return l.LsEntries
}

// Request is the content of request.json.
type Request struct {
	// Op is the operation. Optional in request.json; when present it must
	// match the operation named on the command line.
	Op Op `json:"op,omitempty"`
	// Root is the absolute facility path of the filesystem root. Every path
	// in Args must lie beneath it.
	Root string `json:"root"`
	// RootDir is the local directory opened as the root, when it differs
	// from Root. Empty means Root.
	RootDir string `json:"root_dir,omitempty"`
	// Limits bounds the data the operation reads or writes.
	Limits Limits `json:"limits,omitzero"`
	// Args is the operation's IRI request body: one of the *Request types
	// below, in its specification JSON form.
	Args json.RawMessage `json:"args"`

	// Content is the upload body. Command opens UploadFile for it; it is
	// never part of request.json.
	Content io.Reader `json:"-"`
}

// OpArgs is implemented by every operation's request type.
type OpArgs interface {
	Op() Op
}

// NewRequest builds the request.json content for args.
func NewRequest(root string, limits Limits, args OpArgs) (Request, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return Request{}, err
	}
	return Request{Op: args.Op(), Root: root, Limits: limits, Args: raw}, nil
}

// DecodeArgs decodes r.Args into the request type for op.
func (r Request) DecodeArgs(op Op) (OpArgs, error) {
	var a OpArgs
	switch op {
	case OpLs:
		a = new(LsRequest)
	case OpStat:
		a = new(StatRequest)
	case OpHead:
		a = new(HeadRequest)
	case OpTail:
		a = new(TailRequest)
	case OpView:
		a = new(ViewRequest)
	case OpChecksum:
		a = new(ChecksumRequest)
	case OpFile:
		a = new(FileRequest)
	case OpMkdir:
		a = new(MkdirRequest)
	case OpRm:
		a = new(RmRequest)
	case OpMv:
		a = new(MoveRequest)
	case OpCp:
		a = new(CopyRequest)
	case OpSymlink:
		a = new(SymlinkRequest)
	case OpChmod:
		a = new(ChmodRequest)
	case OpChown:
		a = new(ChownRequest)
	case OpCompress:
		a = new(CompressRequest)
	case OpExtract:
		a = new(ExtractRequest)
	case OpUpload:
		a = new(UploadRequest)
	case OpDownload:
		a = new(DownloadRequest)
	default:
		return nil, newError(KindInvalid, op, "", fmt.Errorf("unknown operation %q", op))
	}
	if len(r.Args) == 0 {
		return nil, newError(KindInvalid, op, "", fmt.Errorf("request has no args"))
	}
	if err := json.Unmarshal(r.Args, a); err != nil {
		return nil, newError(KindInvalid, op, "", fmt.Errorf("decoding args: %w", err))
	}
	return a, nil
}

// The request types below carry the IRI request bodies (PostLsRequest,
// PostStatRequest, and so on). Their JSON field names are the
// specification's. Where the specification's model inherits the reference
// implementation's FilesystemRequestBase, "source_path" is accepted as an
// alias of "path" on input, as the reference implementation does.

// LsRequest is PostLsRequest.
type LsRequest struct {
	Path        string `json:"path"`
	ShowHidden  bool   `json:"showHidden"`
	NumericUID  bool   `json:"numericUid"`
	Recursive   bool   `json:"recursive"`
	Dereference bool   `json:"dereference"`
}

// UnmarshalJSON also accepts the snake_case names (show_hidden,
// numeric_uid) that the reference implementation and the AmSC toolkit use.
func (r *LsRequest) UnmarshalJSON(b []byte) error {
	type plain LsRequest
	var aux struct {
		plain
		ShowHiddenSnake *bool `json:"show_hidden"`
		NumericUIDSnake *bool `json:"numeric_uid"`
	}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	*r = LsRequest(aux.plain)
	if aux.ShowHiddenSnake != nil {
		r.ShowHidden = *aux.ShowHiddenSnake
	}
	if aux.NumericUIDSnake != nil {
		r.NumericUID = *aux.NumericUIDSnake
	}
	return nil
}

// StatRequest is PostStatRequest.
type StatRequest struct {
	Path        string `json:"path"`
	Dereference bool   `json:"dereference"`
}

// HeadRequest is PostHeadRequest. Exactly one of Bytes and Lines is set.
type HeadRequest struct {
	Path         string `json:"path"`
	Bytes        *int64 `json:"bytes,omitempty"`
	Lines        *int64 `json:"lines,omitempty"`
	SkipTrailing bool   `json:"skipTrailing"`
}

// UnmarshalJSON also accepts skip_trailing.
func (r *HeadRequest) UnmarshalJSON(b []byte) error {
	type plain HeadRequest
	var aux struct {
		plain
		Snake *bool `json:"skip_trailing"`
	}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	*r = HeadRequest(aux.plain)
	if aux.Snake != nil {
		r.SkipTrailing = *aux.Snake
	}
	return nil
}

// TailRequest is PostTailRequest. Exactly one of Bytes and Lines is set.
type TailRequest struct {
	Path        string `json:"path"`
	Bytes       *int64 `json:"bytes,omitempty"`
	Lines       *int64 `json:"lines,omitempty"`
	SkipHeading bool   `json:"skipHeading"`
}

// UnmarshalJSON also accepts skip_heading.
func (r *TailRequest) UnmarshalJSON(b []byte) error {
	type plain TailRequest
	var aux struct {
		plain
		Snake *bool `json:"skip_heading"`
	}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	*r = TailRequest(aux.plain)
	if aux.Snake != nil {
		r.SkipHeading = *aux.Snake
	}
	return nil
}

// ViewRequest is PostViewRequest. Size zero reads to the end of the file.
type ViewRequest struct {
	Path   string `json:"path"`
	Size   int64  `json:"size,omitempty"`
	Offset int64  `json:"offset"`
}

// ChecksumRequest is PostChecksumRequest.
type ChecksumRequest struct {
	Path string `json:"path"`
}

// FileRequest is PostFileRequest.
type FileRequest struct {
	Path string `json:"path"`
}

// RmRequest is PostRmRequest.
type RmRequest struct {
	Path string `json:"path"`
}

// DownloadRequest is PostDownloadRequest.
type DownloadRequest struct {
	Path string `json:"path"`
}

// UploadRequest carries the upload operation's "path" query parameter. The
// content travels separately (Request.Content, UploadFile).
type UploadRequest struct {
	Path string `json:"path"`
}

// MkdirRequest is PostMakeDirRequest.
type MkdirRequest struct {
	Path   string `json:"path"`
	Parent bool   `json:"parent"`
}

// UnmarshalJSON accepts source_path for path.
func (r *MkdirRequest) UnmarshalJSON(b []byte) error {
	type plain MkdirRequest
	return unmarshalWithSourcePath(b, (*plain)(r), &r.Path)
}

// MoveRequest is PostMoveRequest.
type MoveRequest struct {
	Path       string `json:"path"`
	TargetPath string `json:"target_path"`
}

// UnmarshalJSON accepts source_path for path.
func (r *MoveRequest) UnmarshalJSON(b []byte) error {
	type plain MoveRequest
	return unmarshalWithSourcePath(b, (*plain)(r), &r.Path)
}

// CopyRequest is PostCopyRequest.
type CopyRequest struct {
	Path        string `json:"path"`
	TargetPath  string `json:"target_path"`
	Dereference bool   `json:"dereference"`
}

// UnmarshalJSON accepts source_path for path.
func (r *CopyRequest) UnmarshalJSON(b []byte) error {
	type plain CopyRequest
	return unmarshalWithSourcePath(b, (*plain)(r), &r.Path)
}

// SymlinkRequest is PostFileSymlinkRequest: Path is the existing target,
// LinkPath the new link.
type SymlinkRequest struct {
	Path     string `json:"path"`
	LinkPath string `json:"link_path"`
}

// UnmarshalJSON accepts source_path for path.
func (r *SymlinkRequest) UnmarshalJSON(b []byte) error {
	type plain SymlinkRequest
	return unmarshalWithSourcePath(b, (*plain)(r), &r.Path)
}

// ChmodRequest is PutFileChmodRequest. Mode is octal, as in "755".
type ChmodRequest struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
}

// UnmarshalJSON accepts source_path for path.
func (r *ChmodRequest) UnmarshalJSON(b []byte) error {
	type plain ChmodRequest
	return unmarshalWithSourcePath(b, (*plain)(r), &r.Path)
}

// ChownRequest is PutFileChownRequest. The operation is not supported.
type ChownRequest struct {
	Path  string `json:"path"`
	Owner string `json:"owner"`
	Group string `json:"group"`
}

// UnmarshalJSON accepts source_path for path.
func (r *ChownRequest) UnmarshalJSON(b []byte) error {
	type plain ChownRequest
	return unmarshalWithSourcePath(b, (*plain)(r), &r.Path)
}

// CompressRequest is PostCompressRequest. MatchPattern is a regular
// expression matched against "./<path relative to Path>" of each regular
// file; when set, only matching files are archived.
type CompressRequest struct {
	Path         string  `json:"path"`
	TargetPath   string  `json:"target_path"`
	MatchPattern *string `json:"match_pattern,omitempty"`
	Dereference  bool    `json:"dereference"`
	Compression  string  `json:"compression,omitempty"`
}

// UnmarshalJSON accepts source_path for path.
func (r *CompressRequest) UnmarshalJSON(b []byte) error {
	type plain CompressRequest
	return unmarshalWithSourcePath(b, (*plain)(r), &r.Path)
}

// ExtractRequest is PostExtractRequest.
type ExtractRequest struct {
	Path        string `json:"path"`
	TargetPath  string `json:"target_path"`
	Compression string `json:"compression,omitempty"`
}

// UnmarshalJSON accepts source_path for path.
func (r *ExtractRequest) UnmarshalJSON(b []byte) error {
	type plain ExtractRequest
	return unmarshalWithSourcePath(b, (*plain)(r), &r.Path)
}

// unmarshalWithSourcePath decodes b into dst and, when "path" is absent or
// null, takes the path from "source_path".
func unmarshalWithSourcePath(b []byte, dst any, path *string) error {
	if err := json.Unmarshal(b, dst); err != nil {
		return err
	}
	if *path != "" {
		return nil
	}
	var alias struct {
		SourcePath *string `json:"source_path"`
	}
	if err := json.Unmarshal(b, &alias); err != nil {
		return err
	}
	if alias.SourcePath != nil {
		*path = *alias.SourcePath
	}
	return nil
}

func (*LsRequest) Op() Op       { return OpLs }
func (*StatRequest) Op() Op     { return OpStat }
func (*HeadRequest) Op() Op     { return OpHead }
func (*TailRequest) Op() Op     { return OpTail }
func (*ViewRequest) Op() Op     { return OpView }
func (*ChecksumRequest) Op() Op { return OpChecksum }
func (*FileRequest) Op() Op     { return OpFile }
func (*MkdirRequest) Op() Op    { return OpMkdir }
func (*RmRequest) Op() Op       { return OpRm }
func (*MoveRequest) Op() Op     { return OpMv }
func (*CopyRequest) Op() Op     { return OpCp }
func (*SymlinkRequest) Op() Op  { return OpSymlink }
func (*ChmodRequest) Op() Op    { return OpChmod }
func (*ChownRequest) Op() Op    { return OpChown }
func (*CompressRequest) Op() Op { return OpCompress }
func (*ExtractRequest) Op() Op  { return OpExtract }
func (*UploadRequest) Op() Op   { return OpUpload }
func (*DownloadRequest) Op() Op { return OpDownload }

// Result is the content of result.json, and the IRI task result. Output
// holds, by operation:
//
//	ls                                         []File
//	stat                                       FileStat
//	head, tail, view                           FileContent
//	checksum                                   FileChecksum
//	file                                       string, a `file -b` style description
//	mkdir, mv, cp, symlink, chmod,
//	compress, extract                          File
//	rm, upload                                 string, a message
//	download                                   string, the content in standard base64
//
// A failed operation's result is {"output": "Error: <message>"}, the form
// the reference implementation uses.
type Result struct {
	Output any `json:"output"`
}

// File is one entry of a listing and the metadata most operations return.
type File struct {
	Name string `json:"name"`
	// Type is file, directory, symlink, fifo, socket, block or char.
	Type string `json:"type"`
	// LinkTarget is the link's content for a symbolic link, else null.
	LinkTarget *string `json:"link_target"`
	User       string  `json:"user"`
	Group      string  `json:"group"`
	// Permissions is the nine-character ls form, as in "rwxr-xr-x".
	Permissions string `json:"permissions"`
	// LastModified is RFC 3339 in UTC, as in "2026-02-21T12:00:00Z".
	LastModified string `json:"last_modified"`
	// Size is the size in bytes, in decimal.
	Size string `json:"size"`
}

// ContentUnit is the unit of a FileContent's positions.
type ContentUnit string

const (
	UnitLines ContentUnit = "lines"
	UnitBytes ContentUnit = "bytes"
)

// FileContent is a segment of a file. StartPosition is inclusive and
// EndPosition exclusive, both counted from the start of the file in
// ContentType units (line numbers count from 0).
type FileContent struct {
	Content       string      `json:"content"`
	ContentType   ContentUnit `json:"content_type"`
	StartPosition int64       `json:"start_position"`
	EndPosition   int64       `json:"end_position"`
}

// FileChecksum is a checksum. Algorithm is always SHA-256 and Checksum is
// lowercase hex.
type FileChecksum struct {
	Algorithm string `json:"algorithm"`
	Checksum  string `json:"checksum"`
}

// FileStat is the stat(2) record. Times are epoch seconds.
type FileStat struct {
	Mode  int64 `json:"mode"`
	Ino   int64 `json:"ino"`
	Dev   int64 `json:"dev"`
	Nlink int64 `json:"nlink"`
	UID   int64 `json:"uid"`
	GID   int64 `json:"gid"`
	Size  int64 `json:"size"`
	Atime int64 `json:"atime"`
	Ctime int64 `json:"ctime"`
	Mtime int64 `json:"mtime"`
}
