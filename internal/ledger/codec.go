package ledger

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

// Format is the version of the ledger file this code writes, and the newest it
// reads.
const Format = 1

// ErrNewerFormat is wrapped by an UnreadableError for a file written by a newer
// burner.
var ErrNewerFormat = errors.New("written by a newer version of burner")

// UnreadableError is a ledger file that can't be trusted. Nothing is written
// over it: burner stops rather than guess at what it held or start an empty one.
type UnreadableError struct {
	Path   string
	Reason string
	Err    error
}

func (e *UnreadableError) Error() string {
	return fmt.Sprintf("the ledger %s can't be read: %s. burner changes nothing until it can: it doesn't guess at "+
		"what the file held and doesn't start an empty one, since that would forget instances and runners that may "+
		"still exist. Put back a good copy of the file, or run a burner that reads this format", e.Path, e.Reason)
}

func (e *UnreadableError) Unwrap() error { return e.Err }

// state is the content of the ledger file.
type state struct {
	Seq      uint64    `json:"seq"`
	Attempts []Attempt `json:"attempts"`
}

// envelope is the file: the format first, then a checksum of the body as it is
// written, then the body. A torn or altered file fails the checksum even where
// it still parses.
type envelope struct {
	Format int             `json:"format"`
	Sum    string          `json:"sum"`
	Body   json.RawMessage `json:"body"`
}

func checksum(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func encode(st *state) ([]byte, error) {
	if st.Attempts == nil {
		st.Attempts = []Attempt{}
	}
	body, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "{\"format\": %d, \"sum\": %q, \"body\": ", Format, checksum(body))
	buf.Write(body)
	buf.WriteString("}\n")
	return buf.Bytes(), nil
}

func decode(path string, data []byte) (*state, error) {
	bad := func(reason string, err error) error {
		return &UnreadableError{Path: path, Reason: reason, Err: err}
	}
	var head struct {
		Format *int `json:"format"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return nil, bad("it isn't whole (cut short or damaged: "+err.Error()+")", err)
	}
	if head.Format == nil {
		return nil, bad("it has no format version", nil)
	}
	if *head.Format > Format {
		return nil, bad(fmt.Sprintf("it is in format %d, %s; this one reads up to format %d",
			*head.Format, ErrNewerFormat, Format), ErrNewerFormat)
	}
	if *head.Format < 1 {
		return nil, bad(fmt.Sprintf("format %d doesn't exist", *head.Format), nil)
	}
	var env envelope
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&env); err != nil {
		return nil, bad("its envelope is damaged: "+err.Error(), err)
	}
	if checksum(env.Body) != env.Sum {
		return nil, bad("its checksum doesn't match its content (damaged)", nil)
	}
	var st state
	dec = json.NewDecoder(bytes.NewReader(env.Body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&st); err != nil {
		return nil, bad("its content doesn't fit format "+fmt.Sprint(Format)+": "+err.Error(), err)
	}
	seen := map[string]bool{}
	handles := map[string]bool{}
	for _, a := range st.Attempts {
		if err := a.check(); err != nil {
			return nil, bad("an entry is invalid: "+err.Error(), err)
		}
		if seen[a.ID] || handles[a.Backend+"/"+a.Handle] {
			return nil, bad("two entries share attempt "+a.ID+" or handle "+a.Handle, nil)
		}
		seen[a.ID], handles[a.Backend+"/"+a.Handle] = true, true
	}
	return &st, nil
}
