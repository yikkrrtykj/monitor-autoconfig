package archive

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/backupkey"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

type scopeFailure struct {
	reason string
	cause  error
}

func (e *scopeFailure) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("%s (%v)", e.reason, e.cause)
	}
	return e.reason
}

func (e *scopeFailure) Unwrap() error { return ErrScopeUnproven }

func scopeReason(err error) string {
	var sf *scopeFailure
	if errors.As(err, &sf) {
		return sf.reason
	}
	return "tsdb_shared_scope_unprovable"
}

func parseLoopbackHTTPURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid loopback prometheus url")
	}
	host := strings.ToLower(u.Hostname())
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return nil, errors.New("prometheus url must be loopback")
	}
	return u, nil
}

type promQueryResponse struct {
	Status string `json:"status"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string `json:"metric"`
			Value  []any             `json:"value"`
		} `json:"result"`
	} `json:"data"`
}

func newLoopbackHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func queryPromVector(ctx context.Context, client *http.Client, baseURL, expr string) ([]struct {
	metric map[string]string
	val    float64
}, error) {
	return queryPromVectorAt(ctx, client, baseURL, expr, 0)
}

// queryPromVectorAt evaluates expr at evalMS (milliseconds since the epoch;
// 0 means now). Archive evidence is always evaluated at the snapshot's last
// sample time so it can be recomputed exactly on a restored copy later.
func queryPromVectorAt(ctx context.Context, client *http.Client, baseURL, expr string, evalMS int64) ([]struct {
	metric map[string]string
	val    float64
}, error) {
	u := strings.TrimRight(baseURL, "/") + "/api/v1/query?query=" + url.QueryEscape(expr)
	if evalMS > 0 {
		u += "&time=" + strconv.FormatFloat(float64(evalMS)/1000, 'f', 3, 64)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("prom query http %d", resp.StatusCode)
	}
	var parsed promQueryResponse
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.Status != "success" {
		return nil, errors.New("prom query invalid response")
	}
	out := make([]struct {
		metric map[string]string
		val    float64
	}, 0, len(parsed.Data.Result))
	for _, r := range parsed.Data.Result {
		var fv float64
		if len(r.Value) == 2 {
			if s, ok := r.Value[1].(string); ok {
				fv, _ = strconv.ParseFloat(s, 64)
			}
		}
		out = append(out, struct {
			metric map[string]string
			val    float64
		}{metric: r.Metric, val: fv})
	}
	return out, nil
}

func queryPromScalar(ctx context.Context, client *http.Client, baseURL, expr string) (int64, bool, error) {
	rows, err := queryPromVector(ctx, client, baseURL, expr)
	if err != nil {
		return 0, false, err
	}
	if len(rows) == 0 {
		return 0, false, nil
	}
	return int64(rows[0].val), true, nil
}

func triggerPromSnapshot(ctx context.Context, client *http.Client, baseURL string) (string, error) {
	u := strings.TrimRight(baseURL, "/") + "/api/v1/admin/tsdb/snapshot"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("tsdb snapshot http %d", resp.StatusCode)
	}
	var parsed struct {
		Status string `json:"status"`
		Data   struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.Status != "success" || parsed.Data.Name == "" {
		return "", errors.New("invalid tsdb snapshot response")
	}
	name := parsed.Data.Name
	if name == "." || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return "", errors.New("unsafe snapshot name")
	}
	return name, nil
}

// attachStandaloneTSDB proves single-Workspace Standalone TSDB isolation,
// triggers a loopback Prometheus TSDB snapshot, and packs it into encrypted
// frames (tsdb.tar.gz.enc) in dstDir.
func attachStandaloneTSDB(ctx context.Context, keys *backupkey.Keyring, keyID, ws, archiveID string, salt []byte, otherWorkspaces int, dstDir string, opt Options) (MetricsArchive, error) {
	if opt.DeployMode != "standalone" {
		return MetricsArchive{}, &scopeFailure{reason: "tsdb_shared_scope_unprovable"}
	}
	if otherWorkspaces > 0 {
		return MetricsArchive{}, &scopeFailure{reason: "tsdb_multi_workspace_shared"}
	}
	u, err := parseLoopbackHTTPURL(opt.PrometheusURL)
	if err != nil {
		return MetricsArchive{}, &scopeFailure{reason: "tsdb_prometheus_not_loopback", cause: err}
	}
	if opt.PrometheusDataDir == "" || !filepath.IsAbs(opt.PrometheusDataDir) {
		return MetricsArchive{}, &scopeFailure{reason: "tsdb_data_dir_unconfigured"}
	}
	st, err := os.Stat(opt.PrometheusDataDir)
	if err != nil || !st.IsDir() {
		return MetricsArchive{}, &scopeFailure{reason: "tsdb_data_dir_missing", cause: err}
	}

	client := newLoopbackHTTPClient(15 * time.Second)
	promBase := u.String()
	for _, label := range []string{"workspace_id", "__meta_workspace_id"} {
		rows, err := queryPromVector(ctx, client, promBase, fmt.Sprintf(`count by (%s) ({%s!=""})`, label, label))
		if err != nil {
			return MetricsArchive{}, &scopeFailure{reason: "tsdb_prometheus_unreachable", cause: err}
		}
		for _, r := range rows {
			if got := r.metric[label]; got != "" && got != ws {
				return MetricsArchive{}, &scopeFailure{reason: "tsdb_foreign_workspace_series"}
			}
		}
	}

	snapName, err := triggerPromSnapshot(ctx, client, promBase)
	if err != nil {
		return MetricsArchive{}, &scopeFailure{reason: "tsdb_snapshot_failed", cause: err}
	}

	snapshotsRoot := filepath.Join(opt.PrometheusDataDir, "snapshots")
	realRoot, err := filepath.EvalSymlinks(snapshotsRoot)
	if err != nil {
		return MetricsArchive{}, &scopeFailure{reason: "tsdb_snapshot_dir_missing", cause: err}
	}
	snapPath := filepath.Join(realRoot, snapName)
	realSnap, err := filepath.EvalSymlinks(snapPath)
	if err != nil {
		return MetricsArchive{}, &scopeFailure{reason: "tsdb_snapshot_dir_missing", cause: err}
	}
	rel, err := filepath.Rel(realRoot, realSnap)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return MetricsArchive{}, &scopeFailure{reason: "tsdb_snapshot_dir_unsafe"}
	}
	defer func() { _ = os.RemoveAll(realSnap) }()

	// The snapshot's own blocks define the archived time range exactly; the
	// evidence is evaluated on the live Prometheus at the last archived
	// sample, so samples that arrive after the snapshot never count.
	minMS, maxMS, err := snapshotRange(realSnap)
	if err != nil {
		return MetricsArchive{}, &scopeFailure{reason: "tsdb_snapshot_empty", cause: err}
	}
	ev, err := collectTSDBEvidence(ctx, client, promBase, ws, minMS, maxMS)
	if err != nil {
		return MetricsArchive{}, err
	}

	key, err := keys.DeriveKey(keyID, salt, "workspace-archive-tsdb/"+archiveID)
	if err != nil {
		return MetricsArchive{}, err
	}
	outPath := filepath.Join(dstDir, MetricsFile)
	outFile, err := os.OpenFile(outPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return MetricsArchive{}, err
	}
	fw := &frameWriter{w: outFile, key: key, id: archiveID + "/tsdb", plain: sha256.New(), data: sha256.New()}

	pr, pw := io.Pipe()
	tarErrCh := make(chan error, 1)
	go func() {
		err := packSnapshotTarGz(realSnap, pw)
		_ = pw.CloseWithError(err)
		tarErrCh <- err
	}()

	buf := make([]byte, 64<<10)
	var copyErr error
	for {
		n, rerr := pr.Read(buf)
		if n > 0 {
			if werr := fw.write(buf[:n]); werr != nil {
				copyErr = werr
				_ = pr.CloseWithError(werr)
				break
			}
		}
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				copyErr = rerr
			}
			break
		}
	}
	tarErr := <-tarErrCh
	if copyErr == nil {
		copyErr = tarErr
	}
	if copyErr == nil {
		copyErr = fw.flush()
	}
	if serr := outFile.Sync(); copyErr == nil {
		copyErr = serr
	}
	if cerr := outFile.Close(); copyErr == nil {
		copyErr = cerr
	}
	if copyErr != nil {
		return MetricsArchive{}, copyErr
	}

	return MetricsArchive{
		Included:     true,
		Mode:         "standalone_single_workspace",
		File:         MetricsFile,
		Frames:       fw.frames,
		PlainBytes:   fw.total,
		PlainSHA256:  hex.EncodeToString(fw.plain.Sum(nil)),
		DataSHA256:   hex.EncodeToString(fw.data.Sum(nil)),
		SnapshotName: snapName,
		RangeStart:   timefmt.Format(time.UnixMilli(minMS).UTC()),
		RangeEnd:     timefmt.Format(time.UnixMilli(maxMS).UTC()),
		SeriesCounts: ev.SeriesByJob,
		Evidence:     &ev,
	}, nil
}

func packSnapshotTarGz(root string, dst io.Writer) error {
	gw := gzip.NewWriter(dst)
	tw := tar.NewWriter(gw)

	var entries []string
	if err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return errors.New("tsdb snapshot contains symlink")
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		entries = append(entries, rel)
		return nil
	}); err != nil {
		_ = tw.Close()
		_ = gw.Close()
		return err
	}
	sort.Strings(entries)

	for _, rel := range entries {
		full := filepath.Join(root, rel)
		info, err := os.Lstat(full)
		if err != nil {
			_ = tw.Close()
			_ = gw.Close()
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			_ = tw.Close()
			_ = gw.Close()
			return errors.New("tsdb snapshot contains symlink")
		}
		slashRel := filepath.ToSlash(rel)
		hdr := &tar.Header{
			Name:    slashRel,
			ModTime: time.Unix(0, 0).UTC(),
		}
		if info.IsDir() {
			hdr.Typeflag = tar.TypeDir
			hdr.Mode = 0o700
			if !strings.HasSuffix(hdr.Name, "/") {
				hdr.Name += "/"
			}
			if err := tw.WriteHeader(hdr); err != nil {
				_ = tw.Close()
				_ = gw.Close()
				return err
			}
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		hdr.Typeflag = tar.TypeReg
		hdr.Mode = 0o600
		hdr.Size = info.Size()
		if err := tw.WriteHeader(hdr); err != nil {
			_ = tw.Close()
			_ = gw.Close()
			return err
		}
		f, err := os.Open(full)
		if err != nil {
			_ = tw.Close()
			_ = gw.Close()
			return err
		}
		_, cerr := io.CopyN(tw, f, info.Size())
		_ = f.Close()
		if cerr != nil {
			_ = tw.Close()
			_ = gw.Close()
			return cerr
		}
	}
	if err := tw.Close(); err != nil {
		_ = gw.Close()
		return err
	}
	return gw.Close()
}

func verifyTSDBFile(dir string, m Manifest, keys *backupkey.Keyring, extractDir string) error {
	ma := m.Components.Metrics
	if m.Completeness != CompletenessComplete || ma.Mode != "standalone_single_workspace" || ma.File != MetricsFile {
		return ErrIntegrity
	}
	salt, err := hex.DecodeString(m.Salt)
	if err != nil {
		return ErrIntegrity
	}
	key, err := keys.DeriveKey(m.KeyID, salt, "workspace-archive-tsdb/"+m.ArchiveID)
	if err != nil {
		return ErrUntrusted
	}
	gcm, err := newGCM(key)
	if err != nil {
		return err
	}
	f, err := os.Open(filepath.Join(dir, MetricsFile))
	if err != nil {
		return err
	}
	defer f.Close()

	pr, pw := io.Pipe()
	readErrCh := make(chan error, 1)
	go func() {
		err := unpackAndValidateTarGz(pr, extractDir)
		_ = pr.CloseWithError(err)
		readErrCh <- err
	}()

	r := bufio.NewReader(f)
	plain := sha256.New()
	var total int64
	frames := 0
	for {
		var hdr [4]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			_ = pw.CloseWithError(ErrIntegrity)
			<-readErrCh
			return ErrIntegrity
		}
		n := binary.BigEndian.Uint32(hdr[:])
		if n < uint32(gcm.NonceSize()) || n > maxFrameBytes {
			_ = pw.CloseWithError(ErrIntegrity)
			<-readErrCh
			return ErrIntegrity
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			_ = pw.CloseWithError(ErrIntegrity)
			<-readErrCh
			return ErrIntegrity
		}
		pt, err := gcm.Open(nil, buf[:gcm.NonceSize()], buf[gcm.NonceSize():], aad(m.ArchiveID+"/tsdb", frames))
		if err != nil {
			_ = pw.CloseWithError(ErrIntegrity)
			<-readErrCh
			return ErrIntegrity
		}
		frames++
		total += int64(len(pt))
		if total > MaxPlainBytes {
			_ = pw.CloseWithError(ErrTooLarge)
			<-readErrCh
			return ErrTooLarge
		}
		plain.Write(pt)
		if _, err := pw.Write(pt); err != nil {
			<-readErrCh
			return ErrIntegrity
		}
	}
	_ = pw.Close()
	if unpackErr := <-readErrCh; unpackErr != nil {
		return unpackErr
	}
	if frames != ma.Frames || total != ma.PlainBytes || hex.EncodeToString(plain.Sum(nil)) != ma.PlainSHA256 {
		return ErrIntegrity
	}
	return nil
}

func unpackAndValidateTarGz(r io.Reader, extractDir string) error {
	gr, err := gzip.NewReader(r)
	if err != nil {
		return ErrIntegrity
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	var unpacked int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return ErrIntegrity
		}
		name := filepath.ToSlash(hdr.Name)
		clean := strings.TrimSuffix(name, "/")
		if clean == "" || clean == "." {
			continue
		}
		if strings.HasPrefix(clean, "/") || strings.Contains(clean, `\`) {
			return ErrScope
		}
		for _, seg := range strings.Split(clean, "/") {
			if seg == ".." || seg == "" {
				return ErrScope
			}
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if extractDir != "" {
				if err := os.MkdirAll(filepath.Join(extractDir, filepath.FromSlash(clean)), 0o700); err != nil {
					return err
				}
			}
		case tar.TypeReg:
			unpacked += hdr.Size
			if hdr.Size < 0 || unpacked > MaxPlainBytes {
				return ErrTooLarge
			}
			if extractDir != "" {
				dst := filepath.Join(extractDir, filepath.FromSlash(clean))
				if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
					return err
				}
				out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
				if err != nil {
					return err
				}
				n, cerr := io.CopyN(out, tr, hdr.Size)
				closeErr := out.Close()
				if cerr != nil || n != hdr.Size || closeErr != nil {
					return ErrIntegrity
				}
			} else {
				if _, err := io.Copy(io.Discard, io.LimitReader(tr, hdr.Size+1)); err != nil {
					return ErrIntegrity
				}
			}
		default:
			return ErrScope
		}
	}
	return nil
}

func drillTSDB(ctx context.Context, archiveDir string, m Manifest, keys *backupkey.Keyring, opt DrillOptions) ([]string, map[string]int64, error) {
	tsdbDir := opt.MetricsTargetDir
	cleanupDir := false
	if tsdbDir != "" {
		if _, err := os.Lstat(tsdbDir); err == nil {
			return nil, nil, ErrTargetExist
		}
		if err := os.MkdirAll(tsdbDir, 0o700); err != nil {
			return nil, nil, err
		}
	} else {
		var err error
		tsdbDir, err = os.MkdirTemp("", "monitor-archive-tsdb-drill-*")
		if err != nil {
			return nil, nil, err
		}
		cleanupDir = true
	}
	if cleanupDir {
		defer func() { _ = os.RemoveAll(tsdbDir) }()
	}

	if err := verifyTSDBFile(archiveDir, m, keys, tsdbDir); err != nil {
		return nil, nil, err
	}
	checks := []string{"metrics_tsdb_extracted"}
	if opt.PrometheusBin == "" {
		if opt.ExtractOnly {
			return checks, nil, nil
		}
		return checks, nil, ErrMetricsDrillNeedsPrometheus
	}
	want := m.Components.Metrics.Evidence
	if want == nil {
		return checks, nil, fmt.Errorf("%w: manifest has no time-series evidence", ErrMetricsMismatch)
	}
	minMS, maxMS, err := snapshotRange(tsdbDir)
	if err != nil || minMS != want.MinTimeMS || maxMS != want.MaxTimeMS {
		return checks, nil, fmt.Errorf("%w: restored block range differs", ErrMetricsMismatch)
	}
	checks = append(checks, "metrics_range_matches")
	queries, err := verifyTSDBWithPrometheus(ctx, opt.PrometheusBin, tsdbDir, *want)
	if err != nil {
		return checks, queries, err
	}
	checks = append(checks, "metrics_prom_started", "metrics_prom_queried", "metrics_counts_match")
	return checks, queries, nil
}

func verifyTSDBWithPrometheus(ctx context.Context, promBin, tsdbDir string, want TSDBEvidence) (map[string]int64, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	cfgDir, err := os.MkdirTemp("", "monitor-drill-prom-cfg-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(cfgDir) }()
	cfgPath := filepath.Join(cfgDir, "prometheus.yml")
	if err := os.WriteFile(cfgPath, []byte("global:\n  scrape_interval: 1m\n"), 0o600); err != nil {
		return nil, err
	}

	var logBuf bytes.Buffer
	promCtx, cancelProm := context.WithCancel(ctx)
	defer cancelProm()
	cmd := exec.CommandContext(promCtx, promBin,
		"--config.file="+cfgPath,
		"--storage.tsdb.path="+tsdbDir,
		"--storage.tsdb.retention.time=100y",
		"--web.listen-address="+addr,
		"--log.level=warn",
	)
	cmd.Stdout = &logBuf
	cmd.Stderr = &logBuf
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	stopProm := func() {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			cancelProm()
			<-done
		}
	}
	defer stopProm()

	baseURL := "http://" + addr
	client := newLoopbackHTTPClient(5 * time.Second)
	ready := false
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/-/ready", nil)
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !ready {
		return nil, fmt.Errorf("restored prometheus not ready: %s", strings.TrimSpace(logBuf.String()))
	}

	// Recompute the evidence at the archived instant and window; attribution
	// checks run again on the restored copy.
	got, err := collectTSDBEvidence(ctx, client, baseURL, want.Workspace, want.MinTimeMS, want.MaxTimeMS)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMetricsMismatch, err)
	}
	queries := map[string]int64{"wan_rx_tx_series": got.WANSeries}
	for job, n := range got.SeriesByJob {
		queries[job] = n
		queries[job+":samples"] = got.SamplesByJob[job]
	}
	if got.WindowSeconds != want.WindowSeconds || got.EvalTimeMS != want.EvalTimeMS ||
		!equalCounts(got.SeriesByJob, want.SeriesByJob) || !equalCounts(got.SamplesByJob, want.SamplesByJob) || got.WANSeries != want.WANSeries {
		return queries, fmt.Errorf("%w: restored series/sample counts differ from the manifest", ErrMetricsMismatch)
	}
	return queries, nil
}

// TSDBEvidence is the content proof of an archived Standalone TSDB: the
// exact block range, the evaluation instant and window, and per-job series
// and sample counts. A restore drill recomputes it on the restored copy and
// requires an exact match.
type TSDBEvidence struct {
	MinTimeMS     int64            `json:"min_time_ms"`
	MaxTimeMS     int64            `json:"max_time_ms"`
	EvalTimeMS    int64            `json:"eval_time_ms"`
	WindowSeconds int64            `json:"window_seconds"`
	SeriesByJob   map[string]int64 `json:"series_by_job"`
	SamplesByJob  map[string]int64 `json:"samples_by_job"`
	WANSeries     int64            `json:"wan_rx_tx_series"`
	Workspace     string           `json:"workspace_id"`
}

// selfScrapeJobs carry no Workspace label (component self-monitoring).
const selfScrapeJobs = "prometheus|blackbox-exporter|snmp-exporter"

// snapshotRange reads every block meta.json of a TSDB directory and returns
// the overall [minTime, maxTime) in milliseconds.
func snapshotRange(dir string) (int64, int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0, err
	}
	var minMS, maxMS int64
	found := false
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name(), "meta.json"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return 0, 0, err
		}
		var meta struct {
			MinTime *int64 `json:"minTime"`
			MaxTime *int64 `json:"maxTime"`
		}
		if err := json.Unmarshal(raw, &meta); err != nil || meta.MinTime == nil || meta.MaxTime == nil || *meta.MaxTime <= *meta.MinTime {
			return 0, 0, fmt.Errorf("block %s: invalid meta.json", e.Name())
		}
		if !found || *meta.MinTime < minMS {
			minMS = *meta.MinTime
		}
		if !found || *meta.MaxTime > maxMS {
			maxMS = *meta.MaxTime
		}
		found = true
	}
	if !found {
		return 0, 0, errors.New("snapshot has no blocks")
	}
	return minMS, maxMS, nil
}

// collectTSDBEvidence evaluates the content proof at the last archived
// sample (block maxTime is exclusive). It fails closed when any series is
// attributed to another Workspace or carries no Workspace label outside the
// component self-scrapes.
// maxEvidenceSeries and maxEvidenceNames bound the evidence collection: an
// archive whose TSDB exceeds them fails closed instead of reading unbounded
// data.
const (
	maxEvidenceSeries = 200000
	maxEvidenceNames  = 500
)

// promSeries lists every series with a sample in [startMS, endMS] through the
// series API (exact range, no lookback window).
func promSeries(ctx context.Context, client *http.Client, base, match string, startMS, endMS int64) ([]map[string]string, error) {
	sec := func(ms int64) string { return strconv.FormatFloat(float64(ms)/1000, 'f', 3, 64) }
	u := strings.TrimRight(base, "/") + "/api/v1/series?match[]=" + url.QueryEscape(match) + "&start=" + sec(startMS) + "&end=" + sec(endMS)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("prom series http %d", resp.StatusCode)
	}
	var parsed struct {
		Status string              `json:"status"`
		Data   []map[string]string `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.Status != "success" {
		return nil, errors.New("prom series invalid response")
	}
	return parsed.Data, nil
}

// collectTSDBEvidence computes the scope and content evidence of a TSDB over
// the exact block range [minMS, maxMS]. Every query is pinned to that range,
// so the same TSDB yields the same evidence whenever it is evaluated. Series
// come from the series API; samples are counted one metric name at a time
// (count_over_time drops __name__, so a multi-metric selector would collide).
func collectTSDBEvidence(ctx context.Context, client *http.Client, base, ws string, minMS, maxMS int64) (TSDBEvidence, error) {
	ev := TSDBEvidence{MinTimeMS: minMS, MaxTimeMS: maxMS, EvalTimeMS: maxMS - 1, Workspace: ws,
		SeriesByJob: map[string]int64{}, SamplesByJob: map[string]int64{}}
	ev.WindowSeconds = (maxMS-minMS+999)/1000 + 1
	fail := func(err error) error { return &scopeFailure{reason: "tsdb_evidence_query_failed", cause: err} }
	series, err := promSeries(ctx, client, base, `{job=~".+"}`, minMS, maxMS-1)
	if err != nil {
		return ev, fail(err)
	}
	if len(series) > maxEvidenceSeries {
		return ev, &scopeFailure{reason: "tsdb_evidence_too_large"}
	}
	self := map[string]bool{}
	for _, j := range strings.Split(selfScrapeJobs, "|") {
		self[j] = true
	}
	names := map[string]bool{}
	for _, s := range series {
		owner, job := s["workspace_id"], s["job"]
		if owner != "" && owner != ws {
			return ev, &scopeFailure{reason: "tsdb_foreign_workspace_series"}
		}
		if owner == "" && !self[job] {
			return ev, &scopeFailure{reason: "tsdb_unattributed_series"}
		}
		ev.SeriesByJob[job]++
		names[s["__name__"]] = true
		if n := s["__name__"]; n == "ifHCInOctets" || n == "ifHCOutOctets" {
			ev.WANSeries++
		}
	}
	if len(ev.SeriesByJob) == 0 {
		return ev, &scopeFailure{reason: "tsdb_snapshot_empty"}
	}
	if len(names) > maxEvidenceNames {
		return ev, &scopeFailure{reason: "tsdb_evidence_too_large"}
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	win := strconv.FormatInt(ev.WindowSeconds, 10) + "s"
	for _, n := range sorted {
		rows, err := queryPromVectorAt(ctx, client, base, `sum by (job) (count_over_time({__name__=`+strconv.Quote(n)+`,job=~".+"}[`+win+`]))`, ev.EvalTimeMS)
		if err != nil {
			return ev, fail(err)
		}
		for _, r := range rows {
			ev.SamplesByJob[r.metric["job"]] += int64(r.val)
		}
	}
	return ev, nil
}

func equalCounts(a, b map[string]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
