package consistency

import (
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

var record = flag.Bool("geotiff.record", false, "re-record testdata/recordings.jsonl.gz from the oracle")

const recordingsFile = "testdata/recordings.jsonl.gz"

// errNoRecording is returned in replay mode for a request nobody recorded.
var errNoRecording = errors.New("no recording of this request: re-record with GEOTIFF_PYTHON=.venv/bin/python go test ./consistency -geotiff.record")

// oracle answers requests from a running consistency/oracle.py or, without
// Python, from the recordings of one. Requests are keyed by a hash of their
// contents; "root", a temporary directory, is left out of the key.
type oracle struct {
	mu  sync.Mutex
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader

	recorded map[string]json.RawMessage // key -> {"ok":...} or {"error":...}
	used     map[string]bool
}

var (
	oracleOnce sync.Once
	theOracle  *oracle
	oracleErr  error
)

func live() bool { return os.Getenv("GEOTIFF_PYTHON") != "" }

// getOracle returns the shared oracle.
func getOracle(t testing.TB) *oracle {
	t.Helper()
	oracleOnce.Do(func() {
		o := &oracle{recorded: map[string]json.RawMessage{}, used: map[string]bool{}}
		theOracle = o
		if err := o.loadRecordings(); err != nil && !*record {
			oracleErr = err
			return
		}
		py := os.Getenv("GEOTIFF_PYTHON")
		if py == "" {
			if *record {
				oracleErr = errors.New("-geotiff.record needs GEOTIFF_PYTHON")
			}
			return
		}
		if !filepath.IsAbs(py) {
			if abs, err := filepath.Abs(filepath.Join("..", py)); err == nil {
				if _, err := os.Stat(abs); err == nil {
					py = abs
				}
			}
		}
		cmd := exec.Command(py, "oracle.py")
		cmd.Stderr = os.Stderr
		in, err := cmd.StdinPipe()
		if err != nil {
			oracleErr = err
			return
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			oracleErr = err
			return
		}
		if err := cmd.Start(); err != nil {
			oracleErr = err
			return
		}
		o.cmd, o.in, o.out = cmd, in, bufio.NewReaderSize(out, 1<<20)
	})
	if oracleErr != nil {
		t.Fatalf("starting the oracle: %v", oracleErr)
	}
	return theOracle
}

func (o *oracle) loadRecordings() error {
	f, err := os.Open(recordingsFile)
	if err != nil {
		return err
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(z)
	for {
		var line struct {
			Key  string          `json:"key"`
			Resp json.RawMessage `json:"resp"`
		}
		if err := dec.Decode(&line); err == io.EOF {
			return nil
		} else if err != nil {
			return fmt.Errorf("%s: %w", recordingsFile, err)
		}
		o.recorded[line.Key] = line.Resp
	}
}

// saveRecordings writes what this run asked. It is called only with -geotiff.record,
// so answers nobody needs any more drop out.
func (o *oracle) saveRecordings() error {
	keys := make([]string, 0, len(o.used))
	for k := range o.used {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	tmp := recordingsFile + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	z, _ := gzip.NewWriterLevel(f, gzip.BestCompression)
	enc := json.NewEncoder(z)
	for _, k := range keys {
		if err := enc.Encode(struct {
			Key  string          `json:"key"`
			Resp json.RawMessage `json:"resp"`
		}{k, o.recorded[k]}); err != nil {
			return err
		}
	}
	if err := z.Close(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, recordingsFile)
}

// pyError is an exception raised in the oracle.
type pyError struct {
	Message string `json:"error"`
	Type    string `json:"type"`
	Trace   string `json:"trace"`
}

func (e *pyError) Error() string { return "python: " + e.Message }

func requestKey(op string, req map[string]any) string {
	copied := make(map[string]any, len(req)+1)
	for k, v := range req {
		if k != "root" {
			copied[k] = v
		}
	}
	copied["op"] = op
	b, err := json.Marshal(copied) // sorted keys, so canonical
	if err != nil {
		panic(err)
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// call runs one operation; result receives the "ok" value.
func (o *oracle) call(op string, req map[string]any, result any) error {
	key := requestKey(op, req)
	o.mu.Lock()
	var resp []byte
	if o.cmd != nil {
		copied := make(map[string]any, len(req)+1)
		for k, v := range req {
			copied[k] = v
		}
		copied["op"] = op
		line, err := json.Marshal(copied)
		if err != nil {
			o.mu.Unlock()
			return err
		}
		if _, err := o.in.Write(append(line, '\n')); err != nil {
			o.mu.Unlock()
			return err
		}
		resp, err = o.out.ReadBytes('\n')
		if err != nil {
			o.mu.Unlock()
			return fmt.Errorf("oracle: %w", err)
		}
		// The trace holds local paths, and nothing reads it from a recording.
		var r map[string]json.RawMessage
		if json.Unmarshal(resp, &r) == nil {
			if _, bad := r["error"]; bad {
				delete(r, "trace")
				resp, _ = json.Marshal(r)
			}
		}
		o.recorded[key] = append(json.RawMessage(nil), resp...)
	} else {
		rec, ok := o.recorded[key]
		if !ok {
			o.mu.Unlock()
			return errNoRecording
		}
		resp = rec
	}
	o.used[key] = true
	o.mu.Unlock()

	var r struct {
		OK json.RawMessage `json:"ok"`
		pyError
	}
	if err := json.Unmarshal(resp, &r); err != nil {
		return fmt.Errorf("oracle: bad response %q: %w", resp, err)
	}
	if r.Message != "" {
		return &r.pyError
	}
	if result != nil {
		return json.Unmarshal(r.OK, result)
	}
	return nil
}

// summary counts what the tests compared, for the line at the end of a run.
type summaryCounts struct {
	mu                                                          sync.Mutex
	files, ifds, blocks, images, pixels, windows, masks         int64
	refused, unsupported, readsRefused                          int64
	written, byteIdentical, valueIdentical, validated, epsgKeys int64
	overviewLevels, overviewIdentical                           int64
	validatorFiles, validatorMessages                           int64
}

func (s *summaryCounts) add(f func(*summaryCounts)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

var summary summaryCounts

// lines says what the tests compared, for the end of a run.
func (s *summaryCounts) lines() []string {
	var out []string
	if s.files > 0 {
		out = append(out, fmt.Sprintf("consistency: %d files, %d IFDs, %d block offsets and sizes, %d images and %d windows (%d pixels) identical, %d masks identical, %d files both refused, %d reads both refused, %d files refused by Go only as unsupported",
			s.files, s.ifds, s.blocks, s.images, s.windows, s.pixels, s.masks, s.refused, s.readsRefused, s.unsupported))
	}
	if s.validatorFiles > 0 {
		out = append(out, fmt.Sprintf("consistency: %d files validated by both validators, %d messages identical", s.validatorFiles, s.validatorMessages))
	}
	if s.written > 0 {
		out = append(out, fmt.Sprintf("consistency: %d COGs written, %d byte-identical to GDAL's, %d value-identical, %d passed both validators",
			s.written, s.byteIdentical, s.valueIdentical, s.validated))
	}
	if s.overviewLevels > 0 {
		out = append(out, fmt.Sprintf("consistency: %d built overview levels compared, %d identical", s.overviewLevels, s.overviewIdentical))
	}
	if s.epsgKeys > 0 {
		out = append(out, fmt.Sprintf("consistency: GeoKeys identical for %d EPSG codes", s.epsgKeys))
	}
	return out
}

// summaryFile holds where the recordings were made and the summary that run ended
// with.
const summaryFile = "testdata/summary.txt"

const platform = runtime.GOOS + "/" + runtime.GOARCH

// sameAsRecorded reports whether a replay may end with these lines. A check whose
// answer is not in the recordings is left out without failing its test, because a Go
// compressor may write other bytes on another processor. Where the recordings were
// made nothing differs, so there a replay has to end as the recorded run did.
func sameAsRecorded(lines []string) bool {
	data, err := os.ReadFile(summaryFile)
	if err != nil {
		fmt.Println("consistency:", err)
		return false
	}
	want := strings.Split(strings.TrimSpace(string(data)), "\n")
	if slices.Equal(want[1:], lines) {
		return true
	}
	fmt.Printf("consistency: the recorded run, on %s, ended with:\n%s\n", want[0], strings.Join(want[1:], "\n"))
	return want[0] != platform
}

func TestMain(m *testing.M) {
	flag.Parse()
	code := m.Run()
	// Where GDAL's answers came from. The line follows every test, so a log without
	// it was cut short.
	if live() {
		fmt.Println("consistency: live, against oracle.py")
	} else {
		fmt.Println("consistency: replay of", recordingsFile)
	}
	lines := summary.lines()
	for _, l := range lines {
		fmt.Println(l)
	}
	if theOracle != nil {
		if theOracle.cmd != nil {
			theOracle.call("exit", nil, nil)
			theOracle.in.Close()
			theOracle.cmd.Wait()
		}
		if *record && code == 0 {
			err := theOracle.saveRecordings()
			if err == nil {
				err = os.WriteFile(summaryFile, []byte(platform+"\n"+strings.Join(lines, "\n")+"\n"), 0o644)
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, "saving recordings:", err)
				code = 1
			}
		}
	}
	// A replay of every test, once, compared what the recorded run did.
	set := func(name string) string { return flag.Lookup(name).Value.String() }
	if code == 0 && !live() && set("test.run") == "" && set("test.skip") == "" && set("test.list") == "" && set("test.count") == "1" && !sameAsRecorded(lines) {
		code = 1
	}
	cleanTemp()
	os.Exit(code)
}

// TestOracleVersions records the versions the comparison ran against.
func TestOracleVersions(t *testing.T) {
	o := getOracle(t)
	var v map[string]any
	if err := o.call("versions", map[string]any{}, &v); err != nil {
		t.Fatal(err)
	}
	t.Logf("%v", v)
}
