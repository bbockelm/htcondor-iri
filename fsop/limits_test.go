package fsop

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"math"
	"strings"
	"testing"
)

// The worst case of each limit's result still fits MaxResultSize: content
// that JSON escapes byte by byte, and a download's base64.
func TestLimitsFitTheResult(t *testing.T) {
	for _, b := range []byte{0xff, 0x01, '<'} {
		content := bytes.Repeat([]byte{b}, int(MaxContentLimit))
		data, err := json.Marshal(Result{Output: FileContent{Content: string(content), ContentType: UnitBytes,
			StartPosition: math.MaxInt64, EndPosition: math.MaxInt64}})
		if err != nil {
			t.Fatal(err)
		}
		if int64(len(data)) > MaxResultSize {
			t.Errorf("content of %#x bytes: result of %d bytes, over %d", b, len(data), MaxResultSize)
		}
		// Invalid UTF-8 is written as � up to Go 1.26 and as the raw
		// three-byte U+FFFD from Go 1.27, so only 0x01 and '<' are held to six.
		if b != 0xff && int64(len(data)) < 5*MaxContentLimit {
			t.Errorf("content of %#x bytes: result of %d bytes; the escape is not the six bytes the limit assumes", b, len(data))
		}
	}
	data, err := json.Marshal(Result{Output: base64.StdEncoding.EncodeToString(make([]byte, MaxDownloadLimit))})
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(data)) > MaxResultSize {
		t.Errorf("download result of %d bytes, over %d", len(data), MaxResultSize)
	}
}

func TestLimitsCheck(t *testing.T) {
	if err := (Limits{}).Check(); err != nil {
		t.Errorf("defaults: %v", err)
	}
	if err := (Limits{View: MaxContentLimit, Head: MaxContentLimit, Tail: MaxContentLimit, Download: MaxDownloadLimit}).Check(); err != nil {
		t.Errorf("at the maxima: %v", err)
	}
	for name, l := range map[string]Limits{
		"view":     {View: MaxContentLimit + 1},
		"head":     {Head: MaxContentLimit + 1},
		"tail":     {Tail: MaxContentLimit + 1},
		"download": {Download: MaxDownloadLimit + 1},
	} {
		err := l.Check()
		if err == nil || !strings.Contains(err.Error(), "the "+name+" limit") {
			t.Errorf("%s over its maximum: err = %v", name, err)
		}
	}
}
