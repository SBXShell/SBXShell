package shell

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	var wire bytes.Buffer
	fw := NewFramedWriter(&wire)
	if _, err := fw.Write([]byte("hello")); err != nil {
		t.Fatalf("write data: %v", err)
	}
	if _, err := fw.Write([]byte(" world")); err != nil {
		t.Fatalf("write data: %v", err)
	}
	update := StateUpdate{
		Cwd:        `C:\box`,
		EnvChanges: []string{`X=1`},
		EnvUnset:   []string{`Y`},
		ErrorLevel: 3,
	}
	if err := fw.SendState(update); err != nil {
		t.Fatalf("SendState: %v", err)
	}

	var forwarded bytes.Buffer
	dec := NewDecoder(&forwarded)
	// Deliver the stream in deliberately small pieces.
	raw := wire.Bytes()
	for i := 0; i < len(raw); i += 3 {
		end := i + 3
		if end > len(raw) {
			end = len(raw)
		}
		if _, err := dec.Write(raw[i:end]); err != nil {
			t.Fatalf("Decoder.Write: %v", err)
		}
	}
	got, ok, err := dec.Result()
	if err != nil || !ok {
		t.Fatalf("Result = (%#v, %v, %v)", got, ok, err)
	}
	if forwarded.String() != "hello world" {
		t.Fatalf("forwarded stderr = %q", forwarded.String())
	}
	if got.Cwd != update.Cwd || got.ErrorLevel != 3 || len(got.EnvChanges) != 1 || len(got.EnvUnset) != 1 {
		t.Fatalf("state = %#v, want %#v", got, update)
	}
}

func TestDecoderTailIsBounded(t *testing.T) {
	var wire bytes.Buffer
	fw := NewFramedWriter(&wire)
	chunk := strings.Repeat("x", 1024)
	for i := 0; i < 80; i++ {
		if _, err := fw.Write([]byte(chunk)); err != nil {
			t.Fatalf("write data: %v", err)
		}
	}
	if err := fw.SendState(StateUpdate{Cwd: `C:\box`}); err != nil {
		t.Fatalf("SendState: %v", err)
	}
	dec := NewDecoder(&bytes.Buffer{})
	if _, err := dec.Write(wire.Bytes()); err != nil {
		t.Fatalf("Decoder.Write: %v", err)
	}
	if _, ok, err := dec.Result(); err != nil || !ok {
		t.Fatalf("Result = (%v, %v)", ok, err)
	}
	if len(dec.Tail()) != maxDiagnostic {
		t.Fatalf("tail length = %d, want %d", len(dec.Tail()), maxDiagnostic)
	}
}

func TestDecoderRejectsMalformedStreams(t *testing.T) {
	validState := func() []byte {
		body, _ := json.Marshal(StateUpdate{Cwd: `C:\box`})
		return body
	}
	frame := func(typ byte, body []byte) []byte {
		var b bytes.Buffer
		_ = writeFrame(&b, typ, body)
		return b.Bytes()
	}
	cases := []struct {
		name string
		data []byte
	}{
		{name: "unknown frame type", data: frame('Z', []byte("x"))},
		{name: "oversized data frame", data: func() []byte {
			var b bytes.Buffer
			var hdr [5]byte
			hdr[0] = frameData
			binary.LittleEndian.PutUint32(hdr[1:], maxFramePayload+1)
			b.Write(hdr[:])
			return b.Bytes()
		}()},
		{name: "oversized state frame", data: func() []byte {
			var b bytes.Buffer
			var hdr [5]byte
			hdr[0] = frameState
			binary.LittleEndian.PutUint32(hdr[1:], maxStatePayload+1)
			b.Write(hdr[:])
			return b.Bytes()
		}()},
		{name: "invalid state json", data: frame(frameState, []byte("{"))},
		{name: "invalid state cwd", data: func() []byte {
			body, _ := json.Marshal(StateUpdate{Cwd: `relative`})
			return frame(frameState, body)
		}()},
		{name: "mxc owned change", data: func() []byte {
			body, _ := json.Marshal(StateUpdate{Cwd: `C:\box`, EnvChanges: []string{"TEMP=x"}})
			return frame(frameState, body)
		}()},
		{name: "duplicate state", data: append(frame(frameState, validState()), frame(frameState, validState())...)},
		{name: "data after state", data: append(frame(frameState, validState()), frame(frameData, []byte("late"))...)},
		{name: "trailing bytes", data: append(frame(frameState, validState()), 'x')},
		{name: "no state", data: frame(frameData, []byte("hello"))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dec := NewDecoder(&bytes.Buffer{})
			_, writeErr := dec.Write(tc.data)
			_, _, resultErr := dec.Result()
			if writeErr == nil && resultErr == nil {
				t.Fatalf("malformed stream was accepted")
			}
		})
	}
}

func TestApplyStateUpdate(t *testing.T) {
	base := []string{`TEMP=C:\base\temp`, `TMP=C:\base\tmp`, `LOCALAPPDATA=C:\base\local`, `Path=C:\bin`, `X=old`}
	update := StateUpdate{
		Cwd:        `C:\box`,
		EnvChanges: []string{`X=new`, `Y=2`},
		EnvUnset:   []string{`PATH`},
		ErrorLevel: 9,
	}
	state, err := ApplyStateUpdate(base, update)
	if err != nil {
		t.Fatalf("ApplyStateUpdate: %v", err)
	}
	if state.Cwd != `C:\box` || state.ErrorLevel != 9 {
		t.Fatalf("state = %#v", state)
	}
	values := make(map[string]string)
	for _, entry := range state.Env {
		if i := strings.IndexByte(entry, '='); i > 0 {
			values[strings.ToUpper(entry[:i])] = entry[i+1:]
		}
	}
	if values["X"] != "new" || values["Y"] != "2" {
		t.Fatalf("env = %#v", values)
	}
	if _, ok := values["PATH"]; ok {
		t.Fatalf("PATH was not unset: %#v", values)
	}
	if values["TEMP"] != `C:\base\temp` || values["TMP"] != `C:\base\tmp` || values["LOCALAPPDATA"] != `C:\base\local` {
		t.Fatalf("MXC-owned environment was not preserved: %#v", values)
	}

	bad := []StateUpdate{
		{Cwd: `C:\box`, EnvChanges: []string{`TEMP=x`}},
		{Cwd: `C:\box`, EnvUnset: []string{`temp`}},
		{Cwd: `C:\box`, EnvChanges: []string{`X=1`, `x=2`}},
		{Cwd: `C:\box`, EnvChanges: []string{`X=1`}, EnvUnset: []string{`x`}},
		{Cwd: `relative`},
		{Cwd: `C:\box`, ErrorLevel: 1 << 40},
	}
	for i, update := range bad {
		if _, err := ApplyStateUpdate(base, update); err == nil {
			t.Errorf("case %d: invalid update was accepted", i)
		}
	}
}

func TestEnvDeltaExcludesMXCOwnedAndSorts(t *testing.T) {
	base := newEnvSet([]string{`TEMP=C:\base\temp`, `TMP=C:\base\tmp`, `LOCALAPPDATA=C:\base\local`, `PATH=C:\bin`, `X=old`, `Z=same`})
	next := newEnvSet([]string{`TEMP=C:\container\temp`, `TMP=C:\container\tmp`, `LOCALAPPDATA=C:\container\local`, `X=new`, `Y=new`, `Z=same`})
	changed, unset := next.changes(base)
	if strings.Join(changed, "\x00") != `X=new`+"\x00"+`Y=new` {
		t.Fatalf("changed = %q", changed)
	}
	if strings.Join(unset, "\x00") != `PATH` {
		t.Fatalf("unset = %q", unset)
	}
}

func TestNormalizeEnvKeepsLastAndSorts(t *testing.T) {
	got := NormalizeEnv([]string{`B=1`, `A=1`, `a=2`, `C=3`})
	want := []string{`a=2`, `B=1`, `C=3`}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("NormalizeEnv = %q, want %q", got, want)
	}
}
