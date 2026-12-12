package fsop

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Command is the `htcondor-iri fsop <op>` subcommand; args are the
// arguments after "fsop". It reads RequestFile (and, for upload,
// UploadFile) from the working directory, performs the operation, and
// writes ResultFile there: the operation's Result on success, else
// ErrorResult. It returns the process exit code: ExitOK, or the exit code
// of the error's Kind (see ExitCode). A request.json that cannot be read or
// parsed, or that names another operation, exits ExitInvalid.
func Command(args []string) int {
	return command(args, ".", os.Stderr)
}

func command(args []string, dir string, stderr io.Writer) int {
	res, err := runCommand(args, dir)
	if err != nil {
		res = ErrorResult(err)
		fmt.Fprintf(stderr, "fsop: %v\n", err)
	}
	if werr := writeResult(filepath.Join(dir, ResultFile), res); werr != nil {
		fmt.Fprintf(stderr, "fsop: writing %s: %v\n", ResultFile, werr)
		if err == nil {
			return ExitFailed
		}
	}
	return ExitCode(err)
}

func runCommand(args []string, dir string) (Result, error) {
	if len(args) != 1 {
		return Result{}, errorf(KindInvalid, "", "", "usage: fsop <op>")
	}
	op := Op(args[0])
	if !op.Valid() {
		return Result{}, errorf(KindInvalid, op, "", "unknown operation %q", args[0])
	}
	data, err := os.ReadFile(filepath.Join(dir, RequestFile))
	if err != nil {
		return Result{}, errorf(KindInvalid, op, "", "reading %s: %v", RequestFile, err)
	}
	var req Request
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return Result{}, errorf(KindInvalid, op, "", "parsing %s: %v", RequestFile, err)
	}
	if req.Op != "" && req.Op != op {
		return Result{}, errorf(KindInvalid, op, "", "%s is for operation %q", RequestFile, req.Op)
	}
	req.Op = op
	if _, err := cleanRoot(req.Root); err != nil {
		return Result{}, errorf(KindInvalid, op, "", "%s: root %q: %v", RequestFile, req.Root, err)
	}
	rootDir := req.RootDir
	if rootDir == "" {
		rootDir = req.Root
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return Result{}, newError(classify(err), op, req.Root, fmt.Errorf("opening filesystem root: %w", stripPathError(err)))
	}
	defer root.Close()
	if op == OpUpload {
		f, err := os.Open(filepath.Join(dir, UploadFile))
		if err != nil {
			return Result{}, errorf(KindInvalid, op, "", "reading %s: %v", UploadFile, err)
		}
		defer f.Close()
		req.Content = f
	}
	return Run(root, req.Root, req)
}

// writeResult writes res to name through a temporary file, so a reader
// never sees a partial result.
func writeResult(name string, res Result) error {
	data, err := json.Marshal(res)
	if err != nil {
		return err
	}
	tmp := name + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, name); err != nil {
		return errors.Join(err, os.Remove(tmp))
	}
	return nil
}
