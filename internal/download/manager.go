// Package download orchestrates torrent, DDL, and NZB downloads across
// clients and watches for completed transfers to import into the library.
package download

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"gamarr/internal/config"
	"gamarr/internal/db"
	"gamarr/internal/fileops"
	"gamarr/internal/flaresolverr"
	"gamarr/internal/nzbget"
	"gamarr/internal/platform"
	"gamarr/internal/qbit"
	"gamarr/internal/sabnzbd"
	"gamarr/internal/safety"
	"gamarr/internal/search"
)

// NotifyCallback is called when a download completes or fails.
// Parameters: userID, notifType, title, message.
type NotifyCallback func(userID, notifType, title, message string)

// Manager handles download orchestration.
type Manager struct {
	cfg          *config.Config
	jobs         *db.JobStore
	qb           *qbit.Client
	transmission *TransmissionClient
	deluge       *DelugeClient
	nzbget       *nzbget.Client
	sab          *sabnzbd.Client
	NotifyFunc   NotifyCallback

	// importing holds the download hashes an import is running for. Two imports
	// of one download race for its path: whichever moves it first wins, and the
	// loser stats the emptied path, reads it as missing and writes a failure
	// blaming the user's mounts. Keyed by hash rather than job id because
	// OrganizeTorrent mints a fresh job per call, so two rows can name one
	// physical download.
	importing sync.Map

	// watching holds the download hashes a watcher goroutine is polling for.
	// Keyed by hash rather than job id, and deliberately not inferred from the
	// job row: a row is persisted and outlives the process, while the goroutine
	// does not, so after a restart every row needs a watcher again and the row
	// cannot stand in for the claim.
	watching sync.Map

	// A FlareSolverr request launches a browser. Serializing those requests
	// avoids a batch of Vimm jobs exhausting a small solver container; file
	// downloads can proceed concurrently as soon as each media ID is known.
	flareSolverrMu sync.Mutex

	// activeDDL holds job IDs whose direct-download worker is still running.
	// Vimm's inner downloader can publish an error just before the outer worker
	// returns, so the persisted status alone cannot safely exclude a second
	// click during that small window.
	activeDDL sync.Map
}

// New creates a new download Manager.
func New(cfg *config.Config, jobs *db.JobStore, qb *qbit.Client) *Manager {
	mgr := &Manager{cfg: cfg, jobs: jobs, qb: qb}

	// Initialize optional download clients.
	if cfg.HasTransmission() {
		mgr.transmission = NewTransmissionClient(cfg)
		slog.Info("Transmission client initialized", "url", cfg.TransmissionURL)
	}
	if cfg.HasDeluge() {
		mgr.deluge = NewDelugeClient(cfg)
		slog.Info("Deluge client initialized", "url", cfg.DelugeURL)
	}
	if cfg.HasNZBGet() {
		mgr.nzbget = nzbget.New(cfg.NZBGetURL, cfg.NZBGetUser, cfg.NZBGetPass)
		slog.Info("NZBGet client initialized", "url", cfg.NZBGetURL)
	}
	if cfg.HasSABnzbd() {
		mgr.sab = sabnzbd.New(cfg.SABnzbdURL, cfg.SABnzbdAPIKey)
		slog.Info("SABnzbd client initialized", "url", cfg.SABnzbdURL)
	}

	return mgr
}

// Jobs returns the job store.
func (m *Manager) Jobs() *db.JobStore { return m.jobs }

// QB returns the qBittorrent client.
func (m *Manager) QB() *qbit.Client { return m.qb }

// Transmission returns the Transmission client (may be nil).
func (m *Manager) Transmission() *TransmissionClient { return m.transmission }

// Deluge returns the Deluge client (may be nil).
func (m *Manager) Deluge() *DelugeClient { return m.deluge }

// NZBGet returns the NZBGet client (may be nil).
func (m *Manager) NZBGet() *nzbget.Client { return m.nzbget }

// newJobID generates an 8-char job ID.
func newJobID() string {
	b := make([]byte, 4)
	_, _ = io.ReadFull(cryptoReader(), b)
	return fmt.Sprintf("%x", b)
}

// jobCompleted returns the fields written when an import finishes successfully.
func jobCompleted(detail string) map[string]interface{} {
	return map[string]interface{}{
		"status": "completed",
		"detail": detail,
	}
}

// DownloadTorrent starts a torrent download.
// Tries clients in order: qBittorrent -> Transmission -> Deluge (first available).
// When selectFiles is true (Minerva archive magnets), the torrent is held until
// matching files are prioritized, then started. Only qBittorrent can do that, so
// such a download never falls back to another client: the rest of the archive
// would come with it.
func (m *Manager) DownloadTorrent(url, infoHash, title, platf, platSlug string, isPC, selectFiles bool) (string, error) {
	if url == "" {
		return "", fmt.Errorf("no download URL")
	}
	if infoHash != "" && (selectFiles || m.hashInCategory(infoHash)) {
		if existing := m.findActiveJobByHashTitle(infoHash, title); existing != "" {
			// Fill in only a row that predates whole_torrent: a row that already has
			// it keeps it, since this request's own selectFiles may disagree.
			if row, ok := m.jobs.Get(existing); ok {
				if _, recorded := row["whole_torrent"]; !recorded {
					m.jobs.Update(existing, "whole_torrent", !selectFiles)
				}
			}
			return existing, nil
		}
	}
	jobID := newJobID()
	m.jobs.Set(jobID, map[string]interface{}{
		"status":        "downloading",
		"title":         title,
		"info_hash":     infoHash,
		"platform":      platf,
		"platform_slug": platSlug,
		"is_pc":         isPC,
		// An archive magnet's job names one member of a shared torrent rather than
		// the download itself.
		"whole_torrent": !selectFiles,
		"error":         nil,
		"detail":        "Sending to download client...",
	})

	added := false
	clientUsed := ""
	var knownBefore map[string]bool

	// Try qBittorrent first.
	if m.cfg.HasQBittorrent() {
		m.jobs.Update(jobID, "detail", "Sending to qBittorrent...")
		// Taken before the add, and only when it will be used: qBittorrent's add
		// returns no id, so the only thing identifying the torrent it created is
		// that it was not there a moment ago. When the indexer published a hash
		// there is nothing to resolve, and this listing sits on the request path.
		if infoHash == "" {
			knownBefore = m.hashesInCategory()
		}
		ok := m.qb.AddTorrentOpts(url, title, m.cfg.QBSavePath, m.cfg.QBCategory, selectFiles)
		if !ok && infoHash != "" && m.hashInCategory(infoHash) {
			// Archive magnets (Minerva) collide on every subsequent title.
			ok = true
			slog.Info("qBittorrent already has torrent, selecting files", "title", title, "hash", infoHash)
		}
		if ok {
			added = true
			clientUsed = "qBittorrent"
		} else {
			slog.Warn("qBittorrent add failed, trying fallback clients", "title", title)
		}
	}

	// Try Transmission.
	if !added && !selectFiles && m.transmission != nil {
		m.jobs.Update(jobID, "detail", "Sending to Transmission...")
		_, err := m.transmission.AddTorrent(url, m.cfg.QBSavePath)
		if err == nil {
			added = true
			clientUsed = "Transmission"
		} else {
			slog.Warn("Transmission add failed", "title", title, "error", err)
		}
	}

	// Try Deluge.
	if !added && !selectFiles && m.deluge != nil {
		m.jobs.Update(jobID, "detail", "Sending to Deluge...")
		opts := map[string]interface{}{
			"download_location": m.cfg.QBSavePath,
		}
		_, err := m.deluge.AddTorrent(url, opts)
		if err == nil {
			added = true
			clientUsed = "Deluge"
		} else {
			slog.Warn("Deluge add failed", "title", title, "error", err)
		}
	}

	if !added {
		reason := "Failed to add torrent to any download client"
		if selectFiles {
			reason = "Archive downloads need qBittorrent, the only client Gamarr can select single files with"
		}
		m.jobs.UpdateMulti(jobID, map[string]interface{}{
			"status": "error",
			"error":  reason,
		})
		return jobID, nil
	}

	m.jobs.Update(jobID, "detail", fmt.Sprintf("Downloading via %s...", clientUsed))
	slog.Info("torrent added", "client", clientUsed, "title", title)

	// Progress and import are only implemented against qBittorrent. Watching it
	// for a torrent another client holds would poll, and log in to, a client that
	// may not exist, for days.
	if clientUsed != "qBittorrent" {
		m.jobs.Update(jobID, "detail", fmt.Sprintf("Sent to %s. Gamarr does not track or import from this client.", clientUsed))
		return jobID, nil
	}

	go func() {
		hash := infoHash
		// An indexer is not obliged to publish an infohash - FitGirl rows carry
		// none - which leaves the job bound to its torrent by title, and a
		// repack's release title and torrent name have nothing in common. The
		// client knows the hash, so ask it rather than giving up the binding.
		// Off the request path because it polls.
		if hash == "" {
			if resolved, ok := m.resolveAddedHash(knownBefore, title); ok {
				hash = resolved
				m.jobs.Update(jobID, "info_hash", resolved)
				slog.Info("resolved infohash from client", "title", title, "hash", resolved)
			} else {
				slog.Warn("no infohash from client, matching on title", "title", title)
			}
		}
		if selectFiles {
			if err := m.startArchiveSelection(hash, title, platf, platSlug, jobID); err != nil {
				slog.Error("archive torrent not started", "title", title, "hash", hash, "error", err)
				m.jobs.UpdateMulti(jobID, map[string]interface{}{
					"status": "error",
					"error":  "Archive download not started: " + err.Error(),
				})
				return
			}
		}
		m.watchGameTorrent(jobID, hash, title, platf, platSlug, isPC)
	}()
	return jobID, nil
}

// hashInCategory reports whether qBittorrent already holds this infohash in the
// configured category.
func (m *Manager) hashInCategory(infoHash string) bool {
	if infoHash == "" || m.qb == nil || !m.cfg.HasQBittorrent() {
		return false
	}
	torrents, err := m.qb.GetTorrents(m.cfg.QBCategory)
	if err != nil {
		return false
	}
	for _, t := range torrents {
		if strings.EqualFold(t.Hash, infoHash) {
			return true
		}
	}
	return false
}

// How long an archive magnet may take to deliver its metadata, and how long
// qBittorrent gets to report priorities it has just been given. Vars so tests
// need not wait them out.
var (
	archiveMetadataTimeout = 10 * time.Minute
	archiveMetadataPoll    = 2 * time.Second
	archiveVerifyAttempts  = 5
	archiveVerifyPoll      = time.Second
)

// startArchiveSelection enables only the wanted ROM in a shared archive and then
// starts the torrent. Any error leaves it unstarted: the archive can run to
// terabytes, so an unverified selection must not be allowed to download.
func (m *Manager) startArchiveSelection(hash, title, platf, platSlug, jobID string) error {
	if hash == "" {
		return fmt.Errorf("the download client did not report an infohash")
	}
	m.maybeRenameArchiveTorrent(hash, platf, platSlug)
	m.jobs.Update(jobID, "detail", "Selecting files in archive torrent...")
	if err := m.selectArchiveFiles(hash, title, jobID); err != nil {
		return err
	}
	if !m.qb.StartTorrent(hash) {
		return fmt.Errorf("qBittorrent refused to start the torrent")
	}
	for _, item := range m.jobs.Items() {
		ih, _ := item.Data["info_hash"].(string)
		if strings.EqualFold(ih, hash) {
			m.jobs.Update(item.ID, "detail", "Downloading...")
		}
	}
	return nil
}

// selectArchiveFiles waits for metadata, then sets file priorities so only the
// ROM matching title (plus files wanted by other active jobs on this hash) download.
func (m *Manager) selectArchiveFiles(hash, title, jobID string) error {
	files := m.waitTorrentFiles(hash)
	if len(files) == 0 {
		return fmt.Errorf("no file list after %s; the torrent stays stopped and can be retried", archiveMetadataTimeout)
	}
	if len(files) == 1 {
		return nil
	}
	matched := matchTorrentFileIndexes(files, title)
	if len(matched) == 0 {
		return fmt.Errorf("no file matching %q among %d files", title, len(files))
	}
	wanted := map[int]bool{}
	for _, idx := range matched {
		wanted[idx] = true
	}
	// Keep files other active jobs on this hash still need.
	for _, item := range m.jobs.Items() {
		if item.ID == jobID {
			continue
		}
		status, _ := item.Data["status"].(string)
		switch status {
		case "downloading", "scanning", "organizing", "metadata", "queued":
		default:
			continue
		}
		ih, _ := item.Data["info_hash"].(string)
		if !strings.EqualFold(ih, hash) {
			continue
		}
		otherTitle, _ := item.Data["title"].(string)
		for _, idx := range matchTorrentFileIndexes(files, otherTitle) {
			wanted[idx] = true
		}
	}
	var keep, skip []int
	for _, idx := range torrentFileIndexes(files) {
		if wanted[idx] {
			keep = append(keep, idx)
		} else {
			skip = append(skip, idx)
		}
	}
	if len(skip) > 0 && !m.qb.SetFilePriority(hash, skip, 0) {
		return fmt.Errorf("failed to skip %d files", len(skip))
	}
	if len(keep) > 0 && !m.qb.SetFilePriority(hash, keep, 1) {
		return fmt.Errorf("failed to enable %d files", len(keep))
	}
	if err := m.verifyArchiveSelection(hash, wanted); err != nil {
		return err
	}
	slog.Info("archive file selection applied", "hash", hash, "title", title, "keep", len(keep), "skip", len(skip))
	return nil
}

// verifyArchiveSelection reads the priorities back: a request qBittorrent
// accepted is not yet proof that only the wanted files are enabled.
func (m *Manager) verifyArchiveSelection(hash string, wanted map[int]bool) error {
	var mismatch error
	for attempt := 0; attempt < archiveVerifyAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(archiveVerifyPoll)
		}
		if mismatch = archiveSelectionMismatch(m.qb.GetTorrentFiles(hash), wanted); mismatch == nil {
			return nil
		}
	}
	return mismatch
}

func archiveSelectionMismatch(files []qbit.TorrentFile, wanted map[int]bool) error {
	if len(files) == 0 {
		return fmt.Errorf("could not read file priorities back")
	}
	indexes := torrentFileIndexes(files)
	enabled := 0
	for i, idx := range indexes {
		if files[i].Priority > 0 {
			enabled++
		}
		if (files[i].Priority > 0) != wanted[idx] {
			return fmt.Errorf("file %d has priority %d after selection", idx, files[i].Priority)
		}
	}
	if enabled == 0 {
		return fmt.Errorf("no file is enabled after selection")
	}
	return nil
}

func archiveTorrentDisplayName(platf, platSlug string) string {
	if n := strings.TrimSpace(platf); n != "" {
		return n
	}
	if s := strings.TrimSpace(platSlug); s != "" {
		return s
	}
	return "Minerva Archive"
}

func isGenericArchiveTorrentName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "minerva_myrient", "minerva myrient":
		return true
	default:
		return false
	}
}

// isArchiveTorrent reports whether a torrent is a shared Minerva archive. The
// name alone is not enough: maybeRenameArchiveTorrent relabels the torrent with
// its platform ("Wii"), but every archive still downloads into a root folder
// named Minerva_Myrient, which is what content_path ends with.
func isArchiveTorrent(t qbit.Torrent) bool {
	if isGenericArchiveTorrentName(t.Name) {
		return true
	}
	if t.ContentPath == "" {
		return false
	}
	return isGenericArchiveTorrentName(filepath.Base(filepath.Clean(t.ContentPath)))
}

// isArchiveShellTitle reports whether a job title only names the archive
// torrent (its relabelled name or Minerva_Myrient) rather than a ROM in it.
func isArchiveShellTitle(title, torrentName string) bool {
	return strings.EqualFold(title, torrentName) || isGenericArchiveTorrentName(title)
}

// refuseArchiveRoot fails an import whose content is a shared archive's root
// folder. A Minerva archive is imported one ROM at a time by the jobs that
// selected its files; the root holds every console's tree that the client
// shares, and every archive's root has the same name, so importing it copies
// unrelated downloads and collides with the previous archive at the
// destination (vault/Minerva_Myrient).
func (m *Manager) refuseArchiveRoot(jobID, contentPath string) bool {
	if !isGenericArchiveTorrentName(filepath.Base(filepath.Clean(contentPath))) {
		return false
	}
	m.jobs.UpdateMulti(jobID, map[string]interface{}{
		"status": "error",
		"error":  fmt.Sprintf("Not importing %s: it is the root folder of a shared archive torrent", contentPath),
		"detail": "Archive ROMs are imported by the jobs that selected them; this job names no ROM in the archive.",
	})
	slog.Warn("refused to import a shared archive's root folder", "job_id", jobID, "path", sanitizeLog(contentPath))
	return true
}

// maybeRenameArchiveTorrent replaces the generic Minerva magnet name with the
// platform label so qBittorrent lists one archive per console, not "Minerva_Myrient".
func (m *Manager) maybeRenameArchiveTorrent(hash, platf, platSlug string) {
	if m.qb == nil || hash == "" {
		return
	}
	want := archiveTorrentDisplayName(platf, platSlug)
	torrents, err := m.qb.GetTorrents(m.cfg.QBCategory)
	if err != nil {
		return
	}
	for _, t := range torrents {
		if !strings.EqualFold(t.Hash, hash) {
			continue
		}
		if strings.EqualFold(t.Name, want) {
			return
		}
		if !isGenericArchiveTorrentName(t.Name) {
			return
		}
		if m.qb.RenameTorrent(hash, want) {
			slog.Info("archive torrent renamed", "hash", hash, "from", t.Name, "to", want)
		}
		return
	}
}

func (m *Manager) waitTorrentFiles(hash string) []qbit.TorrentFile {
	deadline := time.Now().Add(archiveMetadataTimeout)
	for {
		files := m.qb.GetTorrentFiles(hash)
		if len(files) > 0 || time.Now().After(deadline) {
			return files
		}
		time.Sleep(archiveMetadataPoll)
	}
}

// torrentFileIndexes returns the id qBittorrent knows each file by. Its API has
// not always reported one: when every index reads 0 the position is the id.
func torrentFileIndexes(files []qbit.TorrentFile) []int {
	allZero := true
	for _, f := range files {
		if f.Index != 0 {
			allZero = false
			break
		}
	}
	out := make([]int, len(files))
	for i, f := range files {
		out[i] = f.Index
		if allZero {
			out[i] = i
		}
	}
	return out
}

// matchTorrentFileIndexes returns torrent file indexes whose basename matches
// the ROM title (Minerva titles are the filenames inside the archive).
func matchTorrentFileIndexes(files []qbit.TorrentFile, title string) []int {
	want := strings.ToLower(strings.TrimSpace(title))
	if want == "" {
		return nil
	}
	wantBase := strings.ToLower(path.Base(want))
	wantStem := stripFileExt(wantBase)
	indexes := torrentFileIndexes(files)
	var out []int
	for i, f := range files {
		base := strings.ToLower(path.Base(f.Name))
		if base == want || base == wantBase || (wantStem != "" && stripFileExt(base) == wantStem) {
			out = append(out, indexes[i])
		}
	}
	return out
}

func stripFileExt(name string) string {
	ext := path.Ext(name)
	if ext == "" {
		return name
	}
	return strings.TrimSuffix(name, ext)
}

// TorrentFileForTitle returns the torrent file whose basename matches title.
func TorrentFileForTitle(files []qbit.TorrentFile, title string) (qbit.TorrentFile, bool) {
	idxs := matchTorrentFileIndexes(files, title)
	if len(idxs) == 0 {
		return qbit.TorrentFile{}, false
	}
	want := idxs[0]
	usePos := len(files) > 1
	if usePos {
		for _, f := range files {
			if f.Index != 0 {
				usePos = false
				break
			}
		}
	}
	for i, f := range files {
		idx := f.Index
		if usePos {
			idx = i
		}
		if idx == want {
			return f, true
		}
	}
	return qbit.TorrentFile{}, false
}

// hashesInCategory snapshots the hashes the client already holds. A nil result
// means the listing FAILED, which is not the same as the category being empty:
// without the distinction a failed snapshot makes every existing torrent look
// new, and resolveAddedHash would return whichever one it saw first.
func (m *Manager) hashesInCategory() map[string]bool {
	torrents, err := m.qb.GetTorrents(m.cfg.QBCategory)
	if err != nil {
		slog.Warn("could not snapshot the download client before adding", "error", err)
		return nil
	}
	known := make(map[string]bool, len(torrents))
	for _, t := range torrents {
		known[strings.ToLower(t.Hash)] = true
	}
	return known
}

// resolveAddedHash identifies the torrent the client just accepted by
// eliminating the ones it already had. Polls because a magnet takes a moment to
// show up in the listing.
func (m *Manager) resolveAddedHash(knownBefore map[string]bool, title string) (string, bool) {
	if knownBefore == nil {
		return "", false
	}
	for attempt := 0; attempt < 20; attempt++ {
		torrents, err := m.qb.GetTorrents(m.cfg.QBCategory)
		if err == nil {
			var fresh []qbit.Torrent
			for _, t := range torrents {
				if !knownBefore[strings.ToLower(t.Hash)] {
					fresh = append(fresh, t)
				}
			}
			if len(fresh) == 1 {
				return fresh[0].Hash, true
			}
			// Two adds can overlap, so elimination alone is ambiguous here.
			// Prefer the title over picking one arbitrarily.
			for _, t := range fresh {
				if titlesMatch(title, t.Name) {
					return t.Hash, true
				}
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return "", false
}

// DownloadDDL starts a direct download.
func (m *Manager) DownloadDDL(url, vimmID, title, platf, platSlug string, isPC bool) string {
	jobID := newJobID()
	job := map[string]interface{}{
		"status":        "downloading",
		"title":         title,
		"platform":      platf,
		"platform_slug": platSlug,
		"is_pc":         isPC,
		"source_type":   "ddl",
		"error":         nil,
		"detail":        "Starting direct download...",
	}
	// A Vimm vault ID is stable and sufficient to replay the existing download
	// path. Keep it on the private job row so retries survive page reloads and
	// process restarts without exposing it through the downloads response.
	if vimmID != "" {
		job["vimm_id"] = vimmID
	}
	m.jobs.Set(jobID, job)
	go m.ddlDownloadWorker(jobID, url, vimmID, title, platf, platSlug, isPC)
	return jobID
}

// OrganizeTorrent manually triggers organize for a completed torrent.
func (m *Manager) OrganizeTorrent(hash, platf, platSlug string, isPC bool) (string, error) {
	torrents, err := m.qb.GetTorrents(m.cfg.QBCategory)
	if err != nil {
		return "", fmt.Errorf("cannot read the download client: %w", err)
	}
	var torrent *qbit.Torrent
	for i := range torrents {
		if torrents[i].Hash == hash {
			torrent = &torrents[i]
			break
		}
	}
	if torrent == nil {
		return "", fmt.Errorf("torrent not found")
	}
	if torrent.Progress < 1.0 {
		return "", fmt.Errorf("torrent not yet complete")
	}

	// The UI sends the slug it was given and an upper-cased guess at a name;
	// a registry platform has a proper one.
	if name := platform.NameForSlug(platSlug); name != "" && !isPC {
		platf = name
	}

	jobID := newJobID()
	m.jobs.Set(jobID, map[string]interface{}{
		"status":          "organizing",
		"title":           torrent.Name,
		"info_hash":       torrent.Hash,
		"platform":        platf,
		"platform_slug":   platSlug,
		"platform_source": platformSourceManual,
		"is_pc":           isPC,
		"error":           nil,
		"detail":          "Scanning and organizing...",
	})

	// By value: the retry reassigns its torrent as the client republishes it, and
	// torrent points into the slice this read back from the client.
	go m.importFinishedTorrent("manual organize", jobID, *torrent, platf, platSlug, isPC)
	return jobID, nil
}

// torrentWantedComplete reports whether every selected file in a torrent has
// finished. Whole-torrent progress reads 100% once the wanted subset is done,
// but multi-file Minerva archives share one hash across many ROM jobs.
func (m *Manager) torrentWantedComplete(t *qbit.Torrent) bool {
	files := m.qb.GetTorrentFiles(t.Hash)
	if len(files) > 1 {
		hasWanted := false
		for _, f := range files {
			if f.Priority <= 0 {
				continue
			}
			hasWanted = true
			if f.Progress < 1.0 {
				return false
			}
		}
		if hasWanted {
			return true
		}
	}
	return t.Progress >= 1.0 || t.State == "stoppedUP"
}

// jobFileReady reports whether this job's content is ready to import. Minerva
// archive magnets can finish one ROM while the torrent as a whole is still
// downloading.
func (m *Manager) jobFileReady(job map[string]interface{}, torrent qbit.Torrent) bool {
	title := strVal(job, "title")
	if title == "" || strings.EqualFold(title, torrent.Name) || isGenericArchiveTorrentName(title) {
		return torrent.Progress >= 1.0 || torrent.State == "stoppedUP"
	}
	files := m.qb.GetTorrentFiles(torrent.Hash)
	if len(files) == 0 {
		// GetTorrentFiles returns nil on any read error, so an empty listing is a
		// failed read, not a torrent without files. A member job cannot be judged
		// from it.
		if whole, _ := job["whole_torrent"].(bool); !whole {
			return false
		}
	}
	if len(files) <= 1 {
		return torrent.Progress >= 1.0 || torrent.State == "stoppedUP"
	}
	f, ok := TorrentFileForTitle(files, title)
	if !ok {
		// An archive magnet's title names one member, so a miss there means that ROM
		// is absent and the whole tree would be imported in its place. A row without
		// the field predates it, so it keeps the behavior it was written under.
		if whole, _ := job["whole_torrent"].(bool); !whole {
			return false
		}
		return torrent.Progress >= 1.0 || torrent.State == "stoppedUP"
	}
	return f.Progress >= 1.0
}

// importReadyHashJobs starts imports for active jobs on this hash whose selected
// files are ready. Minerva archive magnets share one hash; each ROM finishes on
// its own schedule. Returns true when no active jobs remain on the hash.
func (m *Manager) importReadyHashJobs(t qbit.Torrent, triggerJobID, defaultPlatf, defaultPlatSlug string, defaultPC bool) bool {
	jobs := m.jobsOnHash(t.Hash)
	if triggerJobID != "" && !jobInList(jobs, triggerJobID) {
		if job, ok := m.jobs.Get(triggerJobID); ok {
			jobs = append(jobs, struct {
				ID   string
				Data map[string]interface{}
			}{ID: triggerJobID, Data: job})
		}
	}
	if len(jobs) == 0 {
		return false
	}
	active := 0
	for _, j := range jobs {
		status, _ := j.Data["status"].(string)
		switch status {
		case "completed", "error", "dead_letter", "cleared":
			continue
		}
		active++
		if !m.jobFileReady(j.Data, t) {
			continue
		}
		switch status {
		case "scanning", "organizing":
			continue
		}
		claim := t.Hash
		jobTitle, _ := j.Data["title"].(string)
		if jobTitle != "" && !strings.EqualFold(jobTitle, t.Name) && !isGenericArchiveTorrentName(jobTitle) {
			claim = j.ID
		}
		if _, busy := m.importing.Load(claim); busy {
			continue
		}
		platf, platSlug, isPC := jobImportContext(j.Data, defaultPlatf, defaultPlatSlug, defaultPC)
		via := "job watch"
		if jobTitle != "" && !strings.EqualFold(jobTitle, t.Name) && !isGenericArchiveTorrentName(jobTitle) {
			via = "archive watch"
		}
		go m.importFinishedTorrent(via, j.ID, t, platf, platSlug, isPC)
	}
	return active == 0
}

func (m *Manager) findActiveJobByHashTitle(infoHash, title string) string {
	if infoHash == "" || title == "" {
		return ""
	}
	for _, item := range m.jobs.Items() {
		ih, _ := item.Data["info_hash"].(string)
		if !strings.EqualFold(ih, infoHash) {
			continue
		}
		jt, _ := item.Data["title"].(string)
		if jt != title {
			continue
		}
		switch status, _ := item.Data["status"].(string); status {
		case "downloading", "scanning", "organizing", "queued", "metadata":
			return item.ID
		}
	}
	return ""
}

func jobInList(jobs []struct {
	ID   string
	Data map[string]interface{}
}, id string) bool {
	for _, j := range jobs {
		if j.ID == id {
			return true
		}
	}
	return false
}

func jobImportContext(data map[string]interface{}, defaultPlatf, defaultPlatSlug string, defaultPC bool) (string, string, bool) {
	platf, _ := data["platform"].(string)
	if platf == "" {
		platf = defaultPlatf
	}
	platSlug, _ := data["platform_slug"].(string)
	if platSlug == "" {
		platSlug = defaultPlatSlug
	}
	isPC, ok := data["is_pc"].(bool)
	if !ok {
		isPC = defaultPC
	}
	return platf, platSlug, isPC
}

func (m *Manager) jobsOnHash(hash string) []struct {
	ID   string
	Data map[string]interface{}
} {
	if hash == "" {
		return nil
	}
	var out []struct {
		ID   string
		Data map[string]interface{}
	}
	for _, item := range m.jobs.Items() {
		ih, _ := item.Data["info_hash"].(string)
		if strings.EqualFold(ih, hash) {
			out = append(out, item)
		}
	}
	return out
}

// resolveImportContentPath returns the on-disk path to import for a job. Archive
// ROM jobs name one zip inside a multi-file torrent; everything else uses the
// torrent's published content path.
func (m *Manager) resolveImportContentPath(jobID string, torrent *qbit.Torrent) string {
	contentPath := torrent.ContentPath
	torrentName := torrent.Name
	if contentPath == "" {
		savePath := torrent.SavePath
		if savePath == "" {
			savePath = m.cfg.QBSavePath
		}
		contentPath = filepath.Join(savePath, torrentName)
	}
	jobTitle := ""
	if job, ok := m.jobs.Get(jobID); ok {
		jobTitle, _ = job["title"].(string)
	}
	if jobTitle == "" || strings.EqualFold(jobTitle, torrentName) || isGenericArchiveTorrentName(jobTitle) {
		return contentPath
	}
	files := m.qb.GetTorrentFiles(torrent.Hash)
	if len(files) <= 1 {
		return contentPath
	}
	if f, ok := TorrentFileForTitle(files, jobTitle); ok {
		return torrentFileContentPath(contentPath, f.Name)
	}
	return contentPath
}

// torrentFileContentPath joins a torrent's content root with a selected file name.
// qBittorrent file names include the torrent's internal root folder, which
// content_path already ends with after a rename (Minerva_Myrient → Game Boy).
func torrentFileContentPath(contentPath, fileName string) string {
	rel := filepath.FromSlash(fileName)
	if base := filepath.Base(contentPath); base != "" {
		prefix := base + string(os.PathSeparator)
		rel = strings.TrimPrefix(rel, prefix)
	}
	return filepath.Join(contentPath, rel)
}

// shouldFinishTorrent reports whether the client may drop this torrent after an
// import. Archive magnets keep seeding until every ROM job on the hash finishes.
func (m *Manager) shouldFinishTorrent(hash, torrentName string) bool {
	for _, item := range m.jobs.Items() {
		ih, _ := item.Data["info_hash"].(string)
		if !strings.EqualFold(ih, hash) {
			continue
		}
		title, _ := item.Data["title"].(string)
		if title == "" || strings.EqualFold(title, torrentName) || isGenericArchiveTorrentName(title) {
			continue
		}
		status, _ := item.Data["status"].(string)
		switch status {
		case "completed", "error", "dead_letter", "cleared":
		default:
			return false
		}
	}
	return true
}

// RecoverActiveTorrentJobs reconnects watchers for persisted qBittorrent jobs
// after a Gamarr restart. The client still owns the transfer; only the in-process
// goroutine was lost.
func (m *Manager) RecoverActiveTorrentJobs() {
	if !m.cfg.HasQBittorrent() {
		return
	}
	seen := map[string]bool{}
	for _, item := range m.jobs.Items() {
		hash, _ := item.Data["info_hash"].(string)
		hash = strings.ToLower(strings.TrimSpace(hash))
		if hash == "" {
			continue
		}
		status, _ := item.Data["status"].(string)
		if status != "downloading" && status != "interrupted" {
			continue
		}
		if seen[hash] {
			if detail, _ := item.Data["detail"].(string); detail == "Selecting files in archive torrent..." {
				m.jobs.Update(item.ID, "detail", "Downloading (shared torrent)...")
			}
			continue
		}
		seen[hash] = true
		title, _ := item.Data["title"].(string)
		platf, _ := item.Data["platform"].(string)
		platSlug, _ := item.Data["platform_slug"].(string)
		isPC, _ := item.Data["is_pc"].(bool)
		if status == "interrupted" {
			m.jobs.UpdateMulti(item.ID, map[string]interface{}{
				"status": "downloading",
				"detail": "Recovered - watching download...",
			})
		}
		go m.watchGameTorrent(item.ID, hash, title, platf, platSlug, isPC)
		slog.Info("recovered active torrent job", "title", title, "hash", hash)
	}
}

func (m *Manager) watchGameTorrent(jobID, infoHash, title, platf, platSlug string, isPC bool) {
	// One watcher per torrent, whoever asks. Orphan recovery runs at startup and
	// again on the monitor's run_orphan_recovery command, so a later pass would
	// otherwise start a rival watcher on a torrent already being watched and both
	// would race to import it. The title fallback covers indexers that report no
	// infohash, matching what JobMatchesTorrent does.
	claim := strings.ToLower(infoHash)
	if claim == "" {
		claim = "title:" + strings.ToLower(title)
	}
	if _, busy := m.watching.LoadOrStore(claim, struct{}{}); busy {
		m.jobs.Update(jobID, "detail", "Downloading (shared torrent)...")
		slog.Info("a watcher is already running for this torrent", "title", title)
		return
	}
	defer m.watching.Delete(claim)

	slog.Info("watching game torrent", "title", title, "platform", platf)
	maxWait := 7 * 24 * time.Hour
	start := time.Now()
	fileScanDone := false

	for time.Since(start) < maxWait {
		torrents, err := m.qb.GetTorrents(m.cfg.QBCategory)
		if err != nil {
			slog.Warn("could not read the download client", "title", title, "error", err)
			time.Sleep(5 * time.Second)
			continue
		}
		for _, t := range torrents {
			tName := t.Name
			if !JobMatchesTorrent(infoHash, title, t.Hash, tName) {
				continue
			}

			// Layer 1: scan file list once metadata is available
			if m.cfg.FileListScanEnabled && !fileScanDone && t.Progress > 0 {
				m.jobs.Update(jobID, "detail", "Scanning file list...")
				isSafe, issues := safety.ScanTorrentFileList(m.qb, t.Hash)
				fileScanDone = true
				if !isSafe {
					slog.Warn("file list scan failed", "title", title, "issues", issues)
					// Stopping is enough to keep the files from being imported
					// or run; deleting them throws away a download the
					// operator may well consider legitimate.
					detail := "Dangerous files detected - torrent stopped for review"
					if !m.qb.StopTorrent(t.Hash) {
						slog.Error("could not stop torrent after failed file list scan", "title", title, "hash", t.Hash)
						detail = "Dangerous files detected - could not stop the torrent, review it in your client"
					}
					m.jobs.UpdateMulti(jobID, map[string]interface{}{
						"status": "error",
						"error":  fmt.Sprintf("Blocked: %s", strings.Join(issues, "; ")),
						"detail": detail,
					})
					return
				}
				m.jobs.Update(jobID, "detail", "File list clean. Downloading...")
			}

			if m.importReadyHashJobs(t, jobID, platf, platSlug, isPC) {
				return
			}
		}
		time.Sleep(5 * time.Second)
	}
	m.jobs.UpdateMulti(jobID, map[string]interface{}{
		"status": "error",
		"error":  "Timed out waiting for download",
	})
}

// resolvePlatform runs the detection cascade over finished content and records
// what it finds on the job row. Every import path calls it, so none can drift
// from the others on what a download turns out to be.
func (m *Manager) resolvePlatform(jobID, contentPath, title, platf, platSlug string, isPC bool) (string, string, bool) {
	// An explicit operator choice takes precedence over every detection layer.
	if m.platformChosenManually(jobID) {
		return platf, platSlug, isPC
	}
	// Platform detection from metadata
	if platSlug == "" && !isPC {
		if info, ok := platform.DetectPlatformFromMetadata(contentPath); ok {
			platf, platSlug, isPC = info.Name, info.Slug, info.IsPC
			m.jobs.UpdateMulti(jobID, map[string]interface{}{
				"platform": platf, "platform_slug": platSlug, "is_pc": isPC,
			})
			slog.Info("detected platform from metadata", "platform", platf)
		}
	}

	// Platform detection from files/title
	if platSlug == "" && !isPC {
		if info, ok := platform.DetectPlatformFromFiles(contentPath, title); ok {
			platf, platSlug, isPC = info.Name, info.Slug, info.IsPC
			m.jobs.UpdateMulti(jobID, map[string]interface{}{
				"platform": platf, "platform_slug": platSlug, "is_pc": isPC,
			})
			slog.Info("detected platform from files/title", "platform", platf)
		}
	}

	// A PC classification can arrive from an ambiguous category rather than a
	// real PC release: Newznab 4050 is PC/Games, but it is also where Prowlarr
	// files Nyaa's Software - Games, which is how Switch ROMs get in. The two
	// detections above are skipped once isPC is set, so without this a Nyaa
	// Switch ROM imports into GameVault instead of the Switch ROM library.
	if isPC {
		if info, ok := platform.DetectConsoleROM(contentPath); ok {
			platf, platSlug, isPC = info.Name, info.Slug, info.IsPC
			m.jobs.UpdateMulti(jobID, map[string]interface{}{
				"platform": platf, "platform_slug": platSlug, "is_pc": isPC,
			})
			slog.Info("reclassified PC-tagged download from its ROM files", "platform", platf)
		}
	}

	// A console platform can arrive from search context alone: a result tagged
	// only Console/Other in a SNES search is filed as SNES. When the payload
	// has none of that platform's formats and its ROM extensions name another
	// platform, the files win. A platform chosen by hand is left alone.
	if !isPC && platSlug != "" && !m.platformChosenManually(jobID) {
		if info, ok := platform.ContentConflict(platSlug, contentPath); ok {
			slog.Warn("download content contradicts its platform, reclassifying",
				"title", sanitizeLog(title), "was", platSlug, "now", info.Slug)
			platf, platSlug, isPC = info.Name, info.Slug, info.IsPC
			m.jobs.UpdateMulti(jobID, map[string]interface{}{
				"platform": platf, "platform_slug": platSlug, "is_pc": isPC,
			})
		}
	}

	return platf, platSlug, isPC
}

// platformSourceManual marks a job whose platform the operator picked, which
// the post-download sanity check must not second-guess.
const platformSourceManual = "manual"

func (m *Manager) platformChosenManually(jobID string) bool {
	job, ok := m.jobs.Get(jobID)
	if !ok {
		return false
	}
	src, _ := job["platform_source"].(string)
	return src == platformSourceManual
}

// romDestDir is the ROM library folder a platform's content is filed in:
// GAMES_ROMS_PATH/<slug>, or <slug>-hacks under HACKS_SUFFIX_ROUTING when a
// release or file name looks like a ROM hack. platSlug arrives from the
// download request, so it is kept a single path component that cannot climb
// out of the ROM library root.
func (m *Manager) romDestDir(platSlug string, names ...string) string {
	folder := platform.LibraryFolder(platSlug, m.cfg.HacksSuffixRouting, names...)
	return filepath.Join(m.cfg.GamesRomsPath, sanitizeFilename(folder))
}

// organizeGame imports a finished torrent, reporting whether a failure is worth
// another attempt later. Only a content path that is not there yet is: the
// client may still be moving files into place when the download reads complete.
// retryHint is the row detail a terminal import failure carries: the payload
// is still in the client, so the operator can land it by hand.
const retryHint = "The download is still in the client, so use Retry once the files are in place."

// importMoved reports whether the content tree this attempt was reading has
// been moved away by the client - the one transient shape an import failure
// takes, since the client publishes a finished download by moving it. A tree
// still in place with something missing inside is a real defect and stays
// terminal rather than burning the retry loop on it.
func importMoved(contentPath string) bool {
	_, statErr := os.Stat(contentPath)
	return errors.Is(statErr, os.ErrNotExist)
}

// importTransient reports whether a failed import is the publish race. The
// tree the attempt read being gone is the same-fs rename face. An ENOENT with
// the tree still standing is the cross-device face: a copy+delete publish
// depletes the source over minutes, so the first attempt holds one retry
// cycle and the next attempt's entry guard decides - gone by then means race,
// persisting means a real defect and a terminal failure.
func importTransient(contentPath string, err error, attempt int) bool {
	if importMoved(contentPath) {
		return true
	}
	return errors.Is(err, os.ErrNotExist) && attempt == 1
}

// removePartialDest drops a failed attempt's own partial destination. Debris
// left behind makes the retry die on an existing link or read it as occupied,
// and a cleanup that failed must say so rather than let the next attempt
// misattribute its error to the wrong cause.
func removePartialDest(path string) {
	if err := os.RemoveAll(path); err != nil {
		slog.Error("could not clear a partial import destination", "path", path, "error", err)
	}
}

// destPresent reports whether anything - a real directory, a file, even a
// dangling symlink - sits at dest, since the cleanup must only ever remove
// what this import created.
func destPresent(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// destLocks serialises imports that resolve to the same destination path.
var destLocks sync.Map

// lockDest holds a destination for the whole check-import-clean window, which
// is what makes the absence check a claim rather than a guess. m.importing is
// keyed by torrent hash, so two different torrents whose content folders share
// a basename are not otherwise kept apart: they resolve to one path, and
// without this the second job's finished import can land between the first
// job's absence check and its cleanup, and be deleted as the first job's own
// debris. fileops keeps a separate lock for archive destinations, so a vault
// import holding this one cannot deadlock against it.
func lockDest(path string) func() {
	v, _ := destLocks.LoadOrStore(path, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// occupiedDetail replaces the in-progress detail an error row would otherwise
// keep. Omitting the key leaves "Moving to library..." under a failure.
const occupiedDetail = "Something is already stored at this destination, so the import was refused."

func (m *Manager) organizeGame(jobID string, torrent *qbit.Torrent, platf, platSlug string, isPC bool, attempt int) (retryable bool) {
	contentPath := m.resolveImportContentPath(jobID, torrent)
	if m.refuseArchiveRoot(jobID, contentPath) {
		return false
	}
	torrentName := torrent.Name
	torrentHash := torrent.Hash
	importName := filepath.Base(contentPath)
	if importName == "" || importName == "." {
		importName = torrentName
	}

	if _, statErr := os.Stat(contentPath); statErr != nil {
		// Only a path that is not there yet comes good on its own. A permission
		// error, or a file where a directory belongs, reads the same way on
		// every attempt, and its errno is the only thing naming the cause, so
		// neither gets retried nor discarded.
		//
		// The path comes from the download client. Gamarr has no remote path
		// mapping, so the client's paths have to resolve identically inside
		// this container — the usual cause of a path that exists for the
		// client and not for Gamarr.
		missing := errors.Is(statErr, os.ErrNotExist)
		m.jobs.UpdateMulti(jobID, map[string]interface{}{
			"status": "error",
			"error": fmt.Sprintf("Cannot read the downloaded files at %s: %v — this is the path "+
				"the download client reported; Gamarr must see it at the same path, so "+
				"check the two are mounted the same way", contentPath, statErr),
		})
		slog.Error("content path not readable", "path", contentPath, "error", statErr, "retryable", missing)
		return missing
	}

	platf, platSlug, isPC = m.resolvePlatform(jobID, contentPath, torrentName, platf, platSlug, isPC)

	// DetectConsoleROM above is the first guard on this boundary and is narrow
	// by design, so everything it does not cover arrives here and this if/else
	// is the rest of the guarantee: is_pc comes in unvalidated on several
	// request bodies and is never cross-checked against platform_slug, so a
	// caller can still route a ROM to the vault. Do not restructure it into a
	// form that can reach both arms.
	var importMode fileops.Mode
	if isPC {
		wanted, selectionKnown := m.wantedFiles(torrent)
		dest, mode, archived, err := m.importToVault(contentPath, wanted, selectionKnown)
		importMode = mode
		if err != nil {
			transient := importTransient(contentPath, err, attempt)
			row := map[string]interface{}{
				"status": "error", "error": fmt.Sprintf("Organize failed: %v", err),
			}
			// A refusal is not the publish race: retrying an occupied
			// destination lands on the same refusal, so the hint would lie.
			if errors.Is(err, fileops.ErrDestinationOccupied) {
				row["detail"] = occupiedDetail
			} else if !transient {
				row["detail"] = retryHint
			}
			m.jobs.UpdateMulti(jobID, row)
			return transient
		}
		m.jobs.UpdateMulti(jobID, jobCompleted(importDetail(mode, "GameVault")))
		// The set describes the archive only: a plain folder import writes no
		// tar, so recording wanted paths beside one would be fiction.
		if archived && wanted != nil {
			writeMetadataSidecar(dest, torrentName, platf, platSlug, isPC, "torrent", map[string]interface{}{
				"wanted_files": wanted,
				"wanted_bytes": wanted.WantedBytes(),
			})
		} else {
			writeMetadataSidecar(dest, torrentName, platf, platSlug, isPC, "torrent")
		}
		m.TrackInLibrary(torrentName, platf, platSlug, isPC, dest, 0, "torrent", "prowlarr", "torrent:"+torrentHash)
		m.jobs.LogActivity("download_completed", torrentName, "Organized to GameVault", jobID, nil)
		slog.Info("PC game organized", "name", sanitizeLog(torrentName), "dest", sanitizeLog(dest))
	} else if platSlug != "" {
		destDir := m.romDestDir(platSlug, torrentName, importName)
		os.MkdirAll(destDir, 0755)
		dest := filepath.Join(destDir, sanitizeFilename(importName))
		defer lockDest(dest)()
		destExisted := destPresent(dest)
		mode, err := m.importContent(contentPath, dest)
		importMode = mode
		if err != nil {
			// Evaluated once and reused: the tree can vanish between two live
			// stats, and a cleanup skipped that way would leave the job's own
			// debris reading as pre-existing on every later attempt.
			transient := importTransient(contentPath, err, attempt)
			if !destExisted {
				// Ownership is what licenses the delete, not transience: this
				// attempt found the path empty and holds it, so whatever is
				// there now is its own partial output. A terminal failure is
				// exactly where clearing it matters - the row tells the
				// operator to retry, and a retry against the debris dies on an
				// existing link or reads it as occupied instead.
				removePartialDest(dest)
			}
			row := map[string]interface{}{
				"status": "error", "error": fmt.Sprintf("Organize failed: %v", err),
			}
			if errors.Is(err, fileops.ErrDestinationOccupied) {
				row["detail"] = occupiedDetail
			} else if !transient {
				row["detail"] = retryHint
			}
			m.jobs.UpdateMulti(jobID, row)
			return transient
		}
		m.jobs.UpdateMulti(jobID, jobCompleted(importDetail(mode, fmt.Sprintf("RomM (%s)", platf))))
		writeMetadataSidecar(dest, importName, platf, platSlug, isPC, "torrent")
		m.TrackInLibrary(importName, platf, platSlug, isPC, dest, 0, "torrent", "prowlarr", "torrent:"+torrentHash)
		m.jobs.LogActivity("download_completed", importName, fmt.Sprintf("Organized to %s", platf), jobID, nil)
		slog.Info("ROM organized", "name", sanitizeLog(importName), "dest", sanitizeLog(dest))

		// Experimental: extract archives
		m.maybeExtractArchives(jobID, dest)
	} else {
		m.jobs.UpdateMulti(jobID, jobCompleted("Downloaded (unknown platform, left in staging)"))
		slog.Warn("no platform slug, left in downloads", "name", torrentName)
		return false // Don't delete torrent
	}

	if m.shouldFinishTorrent(torrentHash, torrentName) {
		m.finishTorrent(torrentHash, torrentName, importMode)
	}
	return false
}

// importToVault places finished PC content in the vault and reports the path it
// landed at along with the mode that got it there.
//
// Under VAULT_ARCHIVE_ENABLED a directory is written as a single tar instead of
// being imported as a folder. Writing the archive is itself always a copy, so a
// source-preserving mode reports one and the torrent is left seedable; under
// move the download is dropped, but only once the published archive is
// confirmed to stand in for it.
func (m *Manager) importToVault(src string, wanted fileops.WantedFiles, selectionKnown bool) (dest string, mode fileops.Mode, archived bool, err error) {
	base := filepath.Join(m.cfg.GamesVaultPath, sanitizeFilename(filepath.Base(src)))
	defer lockDest(base)()
	archiveImport := m.vaultArchiveEnabled() && fileops.Archivable(src)

	// Occupancy is decided before either branch, and both take the same answer.
	// Deciding it per branch is how the archive path came to refuse a duplicate
	// while the plain path stored the same game a second time beside it.
	if occ, done, occupied := acceptOccupiedVault(base, src, wanted, archiveImport); occupied {
		if done {
			// Copy however the import is configured. The occupant is only known
			// to be big enough to be an archive of src, which cannot tell this
			// build from another of the same game, so honouring move here would
			// drop a newer download and keep the older build in the library.
			return occ, fileops.ModeCopy, false, nil
		}
		return occ, fileops.ModeCopy, false, fmt.Errorf("%w: %s", fileops.ErrDestinationOccupied, occ)
	}

	if archiveImport {
		dest := fileops.ArchiveDest(base)
		if err := archiveReplace(src, dest, wanted); err != nil {
			slog.Error("vault archive failed, download left in place",
				"src", sanitizeLog(src), "dest", sanitizeLog(dest), "error", err)
			return dest, fileops.ModeCopy, false, err
		}
		return dest, m.archivedImportMode(dest, src, wanted, selectionKnown), true, nil
	}
	mode, err = m.importContent(src, base)
	if err != nil {
		// Occupancy was checked above under the same claim, so base is this
		// attempt's own output, and a retried import against the debris dies
		// on an existing link or reads it as occupied. The archive path above
		// cleans its own partial. Terminal failures need this most: that is
		// the row that tells the operator to retry.
		removePartialDest(base)
	}
	return base, mode, false, err
}

// verifyArchive indirects fileops.VerifyArchive so a test can fail the check
// that authorises dropping a download. It is otherwise unreachable, since the
// only caller runs it on an archive Archive has just written successfully.
var verifyArchive = fileops.VerifyArchive

// archiveReplace indirects fileops.ArchiveReplace so a test can fail the import
// mid-walk.
var archiveReplace = fileops.ArchiveReplace

// fileImport indirects fileops.Import so a test can fail the ROM arm's import.
var fileImport = fileops.Import

// archivedImportMode reports the mode an archive this import just wrote counts
// as. Only for an archive written from src: one that was already there cannot be
// told apart from an archive of another build.
//
// A mode that drops the source needs the published archive confirmed to stand
// in for it first. Failing that the import counts as a copy and the download
// stays, which costs disk rather than content.
func (m *Manager) archivedImportMode(dest, src string, wanted fileops.WantedFiles, selectionKnown bool) fileops.Mode {
	mode := m.importOptions().Mode
	if !selectionKnown {
		// VerifyArchive counts the same files the archive was written from, so
		// with no selection to check them against it confirms a guess against
		// itself and passes whatever was written. That is not the confirmation
		// dropping the download is supposed to rest on.
		slog.Error("keeping the download: its file selection could not be read, so the archive cannot be confirmed",
			"dest", sanitizeLog(dest), "src", sanitizeLog(src))
		return fileops.ModeCopy
	}
	if mode.PreservesSource() {
		// The archive was written, not linked, so a copy is what happened. Every
		// preserving mode takes the same finishTorrent branch, so this changes
		// only the verb the UI reports, and it makes it true.
		return fileops.ModeCopy
	}
	if err := verifyArchive(dest, src, wanted); err != nil {
		slog.Error("keeping the download: the vault archive cannot be confirmed to stand in for it",
			"dest", sanitizeLog(dest), "error", err)
		return fileops.ModeCopy
	}
	return mode
}

// wantedFiles reads the client's per-file priorities at organize time and
// returns what the archive should hold, keyed by path relative to src, with
// sizes. Torrent file names carry the torrent's own folder as their first
// component, which is what src's basename is. A nil result means no selection
// information and the archive then includes everything.
//
// The second return separates the two ways that happens. There is no torrent
// behind a usenet or DDL download, so including everything is the whole of the
// intent and the answer is known. A torrent whose file list would not read is
// a different matter: the placeholders qBittorrent leaves for deselected files
// are indistinguishable from real content without the priorities, so what
// lands in the archive is a guess, and nothing may drop the source on it.
func (m *Manager) wantedFiles(torrent *qbit.Torrent) (fileops.WantedFiles, bool) {
	if torrent.Hash == "" {
		return nil, true
	}
	files := m.qb.GetTorrentFiles(torrent.Hash)
	if len(files) == 0 {
		slog.Error("torrent file list unavailable, importing without a selection",
			"hash", torrent.Hash, "name", sanitizeLog(torrent.Name))
		return nil, false
	}
	// Multi-file torrents root every name at one folder, but that folder is
	// the .torrent's internal name, which a magnet's display name - what the
	// API reports as the torrent's name - need not match. Derive the root
	// from the list itself; falling back to either name would drop subtrees.
	root := ""
	for _, f := range files {
		first, _, found := strings.Cut(f.Name, "/")
		if !found {
			root = ""
			break
		}
		if root == "" {
			root = first + "/"
		} else if first+"/" != root {
			root = ""
			break
		}
	}
	wanted := fileops.WantedFiles{}
	for _, f := range files {
		if f.Priority <= 0 {
			continue
		}
		rel := f.Name
		if root != "" {
			rel = strings.TrimPrefix(f.Name, root)
		}
		if rel == "" {
			rel = filepath.Base(f.Name)
		}
		wanted[rel] = f.Size
	}
	if len(wanted) == 0 {
		// Every file deselected. Nothing was asked for, so nothing is missing.
		return nil, true
	}
	return wanted, true
}

// acceptOccupiedVault decides what an already-occupied vault destination means
// for an import of src: the occupant, whether the import counts as already done,
// and whether anything was there at all.
//
// When occupied, dest is the path that EXISTS, never the one this import would
// have written. A library row aimed at a path nothing wrote reads as a stored
// game to whatever releases download copies, so the two must not be confused.
//
// An occupant only counts as this import when it could be an archive of src.
// "Something is at this name" also covers a stale archive of another build, a
// truncated leftover and a hand-placed file, and accepting those reports content
// as stored that was never stored.
//
// replacingArchive says this import writes the archive at base, so an archive
// already at that name is the file it publishes over rather than an occupant to
// adopt. A folder or plain file at the un-suffixed name is still a duplicate
// decision: it is the other layout holding the same game.
func acceptOccupiedVault(base, src string, wanted fileops.WantedFiles, replacingArchive bool) (dest string, done, occupied bool) {
	occ, exists := fileops.VaultOccupied(base)
	if !exists {
		return "", false, false
	}
	if replacingArchive && occ == fileops.ArchiveDest(base) {
		return "", false, false
	}
	if fileops.ArchiveHolds(occ, src, wanted) {
		// Either a crash lost the job update after publishing, or a collision was
		// swallowed. This is the only trace of either.
		slog.Warn("vault already holds this game, treating the import as done",
			"dest", sanitizeLog(occ), "src", sanitizeLog(src))
		return occ, true, true
	}
	return occ, false, true
}

// finishTorrent decides what happens to the torrent once its content is in the
// library. Under a move import the data is gone from the download directory
// anyway, so the torrent goes with it. Under a source-preserving import the
// torrent is still seedable — removing it (or its files) would throw away the
// ratio the user imported this way to keep, so it is left alone unless
// REMOVE_TORRENT_AFTER_IMPORT asks otherwise, and even then the files stay.
func (m *Manager) finishTorrent(hash, name string, mode fileops.Mode) {
	if !mode.PreservesSource() {
		m.qb.DeleteTorrent(hash, true)
		return
	}
	if m.cfg.RemoveAfterImport {
		m.qb.DeleteTorrent(hash, false)
		slog.Info("removed torrent after import, files kept", "name", sanitizeLog(name), "mode", string(mode))
		return
	}
	slog.Info("torrent left seeding after import", "name", sanitizeLog(name), "mode", string(mode))
}

// importDetail describes a finished import for the job feed, so the UI does
// not claim content was "moved" when it was hardlinked in place.
func importDetail(mode fileops.Mode, target string) string {
	verb := "Moved to"
	switch mode {
	case fileops.ModeHardlink:
		verb = "Hardlinked to"
	case fileops.ModeSymlink:
		verb = "Symlinked to"
	case fileops.ModeCopy:
		verb = "Copied to"
	}
	return fmt.Sprintf("%s %s", verb, target)
}

// How many times an import is re-attempted when the content path is simply not
// there yet, and how long it waits between attempts. The watcher fires the
// moment progress reads complete, which is while the client may still be
// publishing the finished files, so the first attempt can lose that race.
// Tests shorten both.
var (
	importAttempts   = 20
	importRetryDelay = 30 * time.Second
)

// importFinishedTorrent scans and imports a finished torrent, retrying while its
// content path is simply not there yet, and reports whether the job completed.
//
// A client publishes a finished download by renaming it into place, so a path
// missing the instant progress reads complete is a race rather than a verdict.
// Every caller that imports comes through here, which is what makes the retry
// and the claim below cover all of them; the returned bool is a convenience for
// callers that act on success, since the terminal state is written to the job
// row here before returning either way.
func (m *Manager) importFinishedTorrent(via, jobID string, t qbit.Torrent, platf, platSlug string, isPC bool) bool {
	// Record the hash before anything can return. The job row's own copy comes
	// from a request parameter that is empty for any result carrying a .torrent
	// URL rather than a magnet, this is the one place holding the torrent
	// itself, and every exit below leaves a row the UI gates on it - including
	// the refusal, which would otherwise leave a dead end with no button.
	m.jobs.Update(jobID, "info_hash", t.Hash)

	// Claimed here rather than in any caller, so every path that imports is
	// excluded rather than only the one that was looked at. The hash is what two
	// rows naming one download share; archive ROM jobs on that hash import
	// different files and claim by job id instead.
	claim := t.Hash
	if claim == "" {
		claim = jobID
	} else if job, ok := m.jobs.Get(jobID); ok {
		jobTitle, _ := job["title"].(string)
		if jobTitle != "" && !strings.EqualFold(jobTitle, t.Name) && !isGenericArchiveTorrentName(jobTitle) {
			claim = jobID
		}
	}
	if _, busy := m.importing.LoadOrStore(claim, struct{}{}); busy {
		slog.Warn("an import is already running for this download", "via", via, "name", sanitizeLog(t.Name))
		// A refusal has to leave a row the user can act on: left at organizing
		// it would carry no button, count as active and never be pruned.
		m.jobs.UpdateMulti(jobID, map[string]interface{}{
			"status": "error",
			"detail": "Another import is already running for this download.",
		})
		return false
	}
	defer m.importing.Delete(claim)

	attempt := 0
	// Empty means the import wrote its own terminal state and nothing here may
	// overwrite it: a quarantined download has already had its files deleted, and
	// telling the user to go organize it by hand would be wrong.
	var giveUp string
	for {
		attempt++
		retryable := m.organizeWithScan(jobID, &t, platf, platSlug, isPC, attempt)

		if job, ok := m.jobs.Get(jobID); ok {
			if status, _ := job["status"].(string); status == "completed" {
				slog.Info("import completed", "via", via, "name", sanitizeLog(t.Name), "attempts", attempt)
				return true
			}
		}

		if !retryable {
			break
		}
		if attempt >= importAttempts {
			giveUp = fmt.Sprintf("Gave up after %d attempts. The download is still in the client, "+
				"so use Retry once the files are in place.", attempt)
			break
		}

		// organizing is a status the job store rewrites to interrupted on startup.
		// Left at error, a restart during the wait leaves a row reading as retrying
		// with nothing retrying it.
		m.jobs.UpdateMulti(jobID, map[string]interface{}{
			"status": "organizing",
			"detail": fmt.Sprintf("Waiting for the download client to publish the finished files, attempt %d of %d", attempt, importAttempts),
		})
		time.Sleep(importRetryDelay)

		// Ask the client again rather than reusing the value that just failed:
		// content_path changes when the client publishes the finished download.
		fresh, found, err := m.torrentByHash(t.Hash)
		switch {
		case err != nil:
			slog.Warn("could not re-read the torrent, trying again",
				"via", via, "name", sanitizeLog(t.Name), "error", err)
		case !found:
			giveUp = "The download client no longer lists this torrent, so there is nothing left to import."
		default:
			t = fresh
		}
		if giveUp != "" {
			break
		}
	}

	if giveUp != "" {
		m.jobs.UpdateMulti(jobID, map[string]interface{}{
			"status": "error",
			"error":  giveUp,
			"detail": giveUp,
		})
	}
	slog.Warn("import did not complete", "via", via, "name", sanitizeLog(t.Name), "attempts", attempt)
	return false
}

// torrentByHash re-reads a torrent from the client by exact hash. The bool means
// anything only when the error is nil: a read that failed is not evidence the
// client stopped holding the torrent, and acting on it as though it were turns
// one bad request into a permanent give-up.
func (m *Manager) torrentByHash(hash string) (qbit.Torrent, bool, error) {
	torrents, err := m.qb.GetTorrents(m.cfg.QBCategory)
	if err != nil {
		return qbit.Torrent{}, false, err
	}
	for _, t := range torrents {
		if strings.EqualFold(t.Hash, hash) {
			return t, true, nil
		}
	}
	return qbit.Torrent{}, false, nil
}

// organizeWithScan scans a finished torrent and imports it, reporting the same
// retryable signal organizeGame does.
func (m *Manager) organizeWithScan(jobID string, torrent *qbit.Torrent, platf, platSlug string, isPC bool, attempt int) (retryable bool) {
	contentPath := m.resolveImportContentPath(jobID, torrent)
	if m.refuseArchiveRoot(jobID, contentPath) {
		return false
	}
	tName := torrent.Name
	scanPath := contentPath

	m.jobs.UpdateMulti(jobID, map[string]interface{}{
		"status": "scanning", "detail": "Running virus scan...",
	})
	isClean, infected := safety.ScanWithClamAV(scanPath, m.cfg.ClamAVContainer, m.cfg.ClamAVSocket, m.cfg.DockerSocket)
	if !isClean {
		slog.Warn("ClamAV found infections", "title", tName, "infected", infected)
		detail := infected
		if len(detail) > 3 {
			detail = detail[:3]
		}
		m.jobs.UpdateMulti(jobID, map[string]interface{}{
			"status": "error",
			"error":  fmt.Sprintf("Virus detected: %s", strings.Join(detail, "; ")),
			"detail": "Infected files found - download quarantined",
		})
		m.qb.DeleteTorrent(torrent.Hash, true)
		return false
	}
	m.jobs.UpdateMulti(jobID, map[string]interface{}{
		"status": "organizing", "detail": "Scans passed. Moving to library...",
	})
	return m.organizeGame(jobID, torrent, platf, platSlug, isPC, attempt)
}

func (m *Manager) ddlDownloadWorker(jobID, dlURL, vimmID, title, platf, platSlug string, isPC bool) {
	if _, busy := m.activeDDL.LoadOrStore(jobID, struct{}{}); busy {
		slog.Warn("a direct-download worker is already running", "job_id", jobID)
		return
	}
	defer m.activeDDL.Delete(jobID)
	m.runDDLDownloadWorker(jobID, dlURL, vimmID, title, platf, platSlug, isPC)
}

// runDDLDownloadWorker performs a direct download after its caller has claimed
// the job in activeDDL. RetryJob claims before changing the persisted status so
// two simultaneous retry requests cannot both report success.
func (m *Manager) runDDLDownloadWorker(jobID, dlURL, vimmID, title, platf, platSlug string, isPC bool) {
	staging := m.cfg.QBSavePath
	if err := os.MkdirAll(staging, 0755); err != nil {
		slog.Error("cannot create staging dir", "path", staging, "error", err)
		m.jobs.UpdateMulti(jobID, map[string]interface{}{
			"status": "error",
			"error":  fmt.Sprintf("cannot create staging dir %s: %v", staging, err),
		})
		return
	}

	var filepath_ string
	var dlErr error

	if vimmID != "" {
		filepath_ = m.downloadVimmGame(vimmID, staging, jobID)
	} else if dlURL != "" {
		filepath_, dlErr = m.downloadDDL(dlURL, staging, jobID)
	}

	source := m.ddlSourceName(dlURL, vimmID)

	if filepath_ == "" || !pathExists(filepath_) {
		errMsg := "Download failed"
		if dlErr != nil {
			errMsg = fmt.Sprintf("Download failed: %v", dlErr)
		}
		if job, ok := m.jobs.Get(jobID); ok {
			status, _ := job["status"].(string)
			if status == "error" {
				// The downloader already wrote a specific reason; keep it.
				if e, _ := job["error"].(string); e != "" {
					errMsg = e
				}
			} else {
				m.jobs.UpdateMulti(jobID, map[string]interface{}{
					"status": "error", "error": errMsg,
				})
			}
		}
		// A source whose files never arrive is not healthy, whatever its
		// searches say. Recording it here is what lets /api/sources and the
		// scheduler see a download-side outage at all.
		if source != "" {
			search.RecordDownloadFail(source, errMsg)
		}
		return
	}
	if source != "" {
		search.RecordDownloadSuccess(source)
	}

	// ClamAV scan
	m.jobs.UpdateMulti(jobID, map[string]interface{}{
		"status": "scanning", "detail": "Running virus scan...",
	})
	isClean, infected := safety.ScanWithClamAV(filepath_, m.cfg.ClamAVContainer, m.cfg.ClamAVSocket, m.cfg.DockerSocket)
	if !isClean {
		slog.Warn("ClamAV found infections in DDL", "title", title, "infected", infected)
		detail := infected
		if len(detail) > 3 {
			detail = detail[:3]
		}
		m.jobs.UpdateMulti(jobID, map[string]interface{}{
			"status": "error",
			"error":  fmt.Sprintf("Virus detected: %s", strings.Join(detail, "; ")),
		})
		os.Remove(filepath_)
		return
	}

	m.jobs.UpdateMulti(jobID, map[string]interface{}{
		"status": "organizing", "detail": "Moving to library...",
	})
	m.organizeDDLFile(jobID, filepath_, title, platf, platSlug, isPC)
}

// ddlSourceName maps a DDL job back to the health bucket of the source that
// produced it: Vimm jobs carry a vault ID, Myrient jobs a URL under its base.
// Minerva search results download from the Myrient tree, so a job whose
// caller already recorded indexer=Minerva is not visible here — URL host is
// what we have. An unrecognised host records nothing rather than inventing
// a source.
func (m *Manager) ddlSourceName(dlURL, vimmID string) string {
	if vimmID != "" {
		return "vimm"
	}
	if dlURL == "" {
		return ""
	}
	if m.cfg != nil && m.cfg.Sources != nil {
		if base := m.cfg.Sources.Myrient.BaseURL; base != "" && strings.HasPrefix(dlURL, base) {
			return "myrient"
		}
		if base := m.cfg.Sources.Minerva.BaseURL; base != "" && strings.HasPrefix(dlURL, base) {
			return "minerva"
		}
	}
	if u, err := url.Parse(dlURL); err == nil {
		if strings.Contains(u.Host, "minerva-archive") {
			return "minerva"
		}
		if strings.Contains(u.Host, "myrient") {
			return "myrient"
		}
	}
	return ""
}

func (m *Manager) downloadDDL(dlURL, destPath, jobID string) (string, error) {
	// No client Timeout: it would also bound reading the body, and a large file
	// on a slow host takes longer than any fixed limit. The guard ends the
	// request only when the server stops sending.
	client := &http.Client{}
	ctx, guard, stopGuard := newStallGuard(downloadStallTimeout)
	defer stopGuard()
	req, _ := http.NewRequestWithContext(ctx, "GET", dlURL, nil)
	req.Header.Set("User-Agent", "Gamarr/1.0")

	resp, err := client.Do(req)
	if err != nil {
		if guard.Stalled() {
			err = fmt.Errorf("no response from server for %s", downloadStallTimeout)
		}
		slog.Error("DDL download failed", "url", sanitizeLog(dlURL), "error", err)
		return "", err
	}
	defer resp.Body.Close()
	guard.Progress()
	if resp.StatusCode != 200 {
		slog.Error("DDL download failed", "url", sanitizeLog(dlURL), "status", resp.StatusCode)
		return "", fmt.Errorf("HTTP %d from server", resp.StatusCode)
	}

	total := resp.ContentLength
	cd := resp.Header.Get("Content-Disposition")
	fnRe := regexp.MustCompile(`filename="?([^";\n]+)"?`)
	var filename string
	if m := fnRe.FindStringSubmatch(cd); m != nil {
		filename = strings.TrimSpace(m[1])
	} else {
		parts := strings.Split(strings.Split(dlURL, "?")[0], "/")
		filename = parts[len(parts)-1]
	}
	// The filename comes from the remote server (Content-Disposition or URL);
	// never let it name a path outside the staging dir.
	filename = sanitizeFilename(filename)

	fp, err := safeChild(destPath, filename)
	if err != nil {
		slog.Error("DDL rejected unsafe filename", "filename", sanitizeLog(filename))
		return "", err
	}
	f, err := os.Create(fp)
	if err != nil {
		slog.Error("DDL cannot create file", "path", sanitizeLog(fp), "error", err)
		return "", fmt.Errorf("cannot create file %s: %v", fp, err)
	}
	defer f.Close()

	downloaded := int64(0)
	lastUpdate := time.Now()
	buf := make([]byte, 256*1024)
	var writeErr error

	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			guard.Progress()
			if _, writeErr = f.Write(buf[:n]); writeErr != nil {
				break
			}
			downloaded += int64(n)
			if time.Since(lastUpdate) > 2*time.Second && total > 0 {
				pct := float64(downloaded) / float64(total) * 100
				m.jobs.Update(jobID, "detail",
					fmt.Sprintf("Downloading... %.1f%% (%s/%s)", pct, search.HumanSize(downloaded), search.HumanSize(total)))
				lastUpdate = time.Now()
			}
		}
		if readErr != nil {
			if guard.Stalled() {
				writeErr = fmt.Errorf("no data for %s", downloadStallTimeout)
			} else if readErr != io.EOF {
				writeErr = readErr
			}
			break
		}
	}
	// Don't report a truncated file as a finished download — a dropped
	// connection or full disk would otherwise pass a partial archive to the
	// scan/organize pipeline as if it were complete.
	if writeErr != nil {
		os.Remove(fp)
		return "", fmt.Errorf("download interrupted after %s: %w", search.HumanSize(downloaded), writeErr)
	}
	if total > 0 && downloaded != total {
		os.Remove(fp)
		return "", fmt.Errorf("incomplete download: got %s of %s", search.HumanSize(downloaded), search.HumanSize(total))
	}
	m.jobs.Update(jobID, "detail", fmt.Sprintf("Downloaded %s", search.HumanSize(downloaded)))
	return fp, nil
}

// The live vault page names the form dl-form (hyphen); dl_form is what older
// captures and the JS submit handler use. Accept every spelling seen so far.
var vimmFormRe = regexp.MustCompile(`(?is)(<form\b[^>]*\bid=["'](?:dl[-_]form|download_form)["'][^>]*>)(.*?)</form\s*>`)
var vimmActionRe = regexp.MustCompile(`(?i)\baction\s*=\s*["']([^"']+)["']`)
var vimmInputRe = regexp.MustCompile(`(?is)<input\b[^>]*>`)
var vimmMediaNameRe = regexp.MustCompile(`(?i)\bname\s*=\s*["']mediaId["']`)
var vimmValueRe = regexp.MustCompile(`(?i)\bvalue\s*=\s*["'](\d+)["']`)
var vimmMediaAssignmentRe = regexp.MustCompile(`(?i)\b(?:const|let|var)\s+(?:allMedia|media)\s*=\s*`)
var vimmJSMediaRe = regexp.MustCompile(`(?i)["']ID["']\s*:\s*["']?(\d+)`)
var vimmPositiveIDRe = regexp.MustCompile(`^[1-9]\d*$`)
var vimmDLRe = regexp.MustCompile(`(//dl\d*\.vimm\.net/[^"']*)`)
var vimmCDFilenameRe = regexp.MustCompile(`filename="?([^";\n]+)"?`)

// Vimm's Lair fronts its vault pages with a Cloudflare Turnstile challenge and
// only renders the download form to a session that passed it. A plain HTTP
// client never gets the form, so a page carrying these markers is the gate
// itself, not a parsing miss. A configured FlareSolverr instance can render
// the page; without one the existing actionable failure remains.
var vimmChallengeRe = regexp.MustCompile(`cf-turnstile|Checking if you are human`)

// vimmChallengeError is the job error for a Turnstile-gated page. It names the
// cause so the failure is a decision the user can act on, not a dead end.
const vimmChallengeError = "Vimm's Lair requires a Cloudflare Turnstile check. Set FLARESOLVERR_URL to enable Vimm downloads, or try another source for this title."

const vimmFlareSolverrChallengeError = "FlareSolverr returned Vimm's Turnstile page instead of the vault page. Check the service, adjust FLARESOLVERR_TABS_TILL_VERIFY, or increase its max timeout."

// vimmIsChallenge reports whether a Vimm response is the Turnstile gate.
func vimmIsChallenge(pageText string) bool {
	return vimmChallengeRe.MatchString(pageText)
}

// The gate page keeps the system's letter index (#, A–Z) above the Turnstile
// widget. A letter with no games is a grey span rather than a link.
var (
	vimmLetterIndexRe = regexp.MustCompile(`(?is)<nav\b[^>]*\bid=["']vaultMenu["'][^>]*>(.*?)</nav\s*>`)
	vimmEmptyLetterRe = regexp.MustCompile(`(?is)<span\b[^>]*>\s*(?:#|[A-Z])\s*</span>`)
)

// vimmGateTabs fits the configured Tab count to one gate page. The count is
// for a system whose index links every letter; each letter without games is
// one Tab stop fewer before the checkbox (GameCube has no Q games, so 73
// rather than 74). A page without the index keeps the configured count.
func vimmGateTabs(pageText string, tabsTillVerify int) int {
	index := vimmLetterIndexRe.FindStringSubmatch(pageText)
	if index == nil {
		return tabsTillVerify
	}
	fitted := tabsTillVerify - len(vimmEmptyLetterRe.FindAllString(index[1], -1))
	if flaresolverr.ValidateTabsTillVerify(fitted) != nil {
		return tabsTillVerify
	}
	return fitted
}

// vimmDownloadPause is the courtesy delay between fetching the vault page and
// hitting the download host. Tests set it to 0.
var vimmDownloadPause = 3 * time.Second

func parseVimmDownloadForm(pageText string) (actionURL, mediaID string) {
	if form := vimmFormRe.FindStringSubmatch(pageText); form != nil {
		if m := vimmActionRe.FindStringSubmatch(form[1]); m != nil {
			actionURL = m[1]
		}
		// This hidden field is the authoritative selected/default release. Scope
		// it to the download form so another form cannot supply a false ID.
		for _, input := range vimmInputRe.FindAllString(form[2], -1) {
			if !vimmMediaNameRe.MatchString(input) {
				continue
			}
			if m := vimmValueRe.FindStringSubmatch(input); m != nil && vimmPositiveIDRe.MatchString(m[1]) {
				mediaID = m[1]
				break
			}
		}
	}
	if mediaID == "" {
		mediaID = vimmMediaIDFromScript(pageText)
	}
	if actionURL == "" {
		if m := vimmDLRe.FindStringSubmatch(pageText); m != nil && mediaID != "" {
			actionURL = m[1]
		}
	}
	return actionURL, mediaID
}

// vimmMediaIDFromScript reads only Vimm's declared media array. Looking for a
// generic "ID" across the whole page can select analytics or ad data instead.
// A multi-disc page has two independent selectors, so without the rendered
// hidden field only a single entry or its explicit SortOrder=1 default is safe.
func vimmMediaIDFromScript(pageText string) string {
	for _, loc := range vimmMediaAssignmentRe.FindAllStringIndex(pageText, -1) {
		array := javascriptArrayAt(pageText, loc[1])
		if array == "" {
			continue
		}
		var entries []struct {
			ID        json.RawMessage `json:"ID"`
			SortOrder json.RawMessage `json:"SortOrder"`
		}
		if err := json.Unmarshal([]byte(array), &entries); err == nil {
			valid := make([]struct {
				id        string
				sortOrder int
			}, 0, len(entries))
			for _, entry := range entries {
				id := vimmJSONDecimal(entry.ID)
				if id == "" || id == "0" {
					continue
				}
				sortOrder, _ := strconv.Atoi(vimmJSONDecimal(entry.SortOrder))
				valid = append(valid, struct {
					id        string
					sortOrder int
				}{id: id, sortOrder: sortOrder})
			}
			if len(valid) == 1 {
				return valid[0].id
			}
			defaultID := ""
			for _, entry := range valid {
				if entry.sortOrder != 1 {
					continue
				}
				if defaultID != "" {
					defaultID = ""
					break
				}
				defaultID = entry.id
			}
			if defaultID != "" {
				return defaultID
			}
			continue
		}

		// Older page captures are not always strict JSON. Retain a conservative
		// fallback only when the scoped array contains exactly one ID.
		matches := vimmJSMediaRe.FindAllStringSubmatch(array, -1)
		if len(matches) == 1 && vimmPositiveIDRe.MatchString(matches[0][1]) {
			return matches[0][1]
		}
	}
	return ""
}

func vimmJSONDecimal(raw json.RawMessage) string {
	value := strings.TrimSpace(string(raw))
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		var decoded string
		if json.Unmarshal(raw, &decoded) != nil {
			return ""
		}
		value = decoded
	}
	if !vimmPositiveIDRe.MatchString(value) {
		return ""
	}
	return value
}

// javascriptArrayAt returns the balanced array immediately after a variable
// assignment, ignoring brackets inside quoted strings.
func javascriptArrayAt(text string, offset int) string {
	for offset < len(text) && (text[offset] == ' ' || text[offset] == '\t' || text[offset] == '\r' || text[offset] == '\n') {
		offset++
	}
	if offset >= len(text) || text[offset] != '[' {
		return ""
	}
	start, depth := offset, 0
	var quote byte
	escaped := false
	for i := offset; i < len(text); i++ {
		c := text[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return text[start : i+1]
			}
		}
	}
	return ""
}

func resolveVimmAction(gameURL, action string) string {
	if action == "" {
		return ""
	}
	if strings.HasPrefix(action, "//") {
		scheme := "https:"
		if u, err := url.Parse(gameURL); err == nil && u.Scheme != "" {
			scheme = u.Scheme + ":"
		}
		return scheme + action
	}
	base, err := url.Parse(gameURL)
	if err != nil {
		return action
	}
	ref, err := url.Parse(action)
	if err != nil {
		return action
	}
	return base.ResolveReference(ref).String()
}

func vimmGETURL(actionURL, mediaID string) string {
	u, err := url.Parse(actionURL)
	if err != nil {
		return actionURL
	}
	q := u.Query()
	q.Set("mediaId", mediaID)
	u.RawQuery = q.Encode()
	return u.String()
}

func vimmDownloadURLs(actionURL, mediaID string) []string {
	return []string{vimmGETURL(actionURL, mediaID)}
}

func vimmVaultURL(m *Manager, gameID string) string {
	base := "https://vimm.net/vault/"
	if m.cfg != nil && m.cfg.Sources != nil && m.cfg.Sources.Vimm.BaseURL != "" {
		base = m.cfg.Sources.Vimm.BaseURL
	}
	if !strings.HasSuffix(base, "/") {
		base += "/"
	}
	return base + gameID
}

func vimmOrigin(gameURL string) string {
	u, err := url.Parse(gameURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "https://vimm.net"
	}
	return u.Scheme + "://" + u.Host
}

func vimmLooksLikeFile(r *http.Response) bool {
	// 206 Content-Length is the slice, not the file. We never send Range, so
	// only a full 200 is a complete download.
	if r.StatusCode != 200 {
		return false
	}
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	return !strings.Contains(ct, "text/html")
}

// flareSolverrOptions resolves the environment-only startup configuration.
func (m *Manager) flareSolverrOptions() (string, int, int) {
	maxTimeout := m.cfg.FlareSolverrMaxTimeout
	if flaresolverr.ValidateMaxTimeout(maxTimeout) != nil {
		maxTimeout = flaresolverr.DefaultMaxTimeout
	}
	tabsTillVerify := m.cfg.FlareSolverrTabsTillVerify
	if flaresolverr.ValidateTabsTillVerify(tabsTillVerify) != nil {
		tabsTillVerify = flaresolverr.DefaultVimmTabsTillVerify
	}
	return strings.TrimSpace(m.cfg.FlareSolverrURL), maxTimeout, tabsTillVerify
}

func (m *Manager) fetchWithFlareSolverr(ctx context.Context, apiURL, targetURL string, maxTimeout, tabsTillVerify int) (flaresolverr.Solution, error) {
	// Jackett serializes solver requests too: every call launches a browser,
	// and an auto-download batch should not exhaust the solver's memory.
	m.flareSolverrMu.Lock()
	defer m.flareSolverrMu.Unlock()
	return flaresolverr.Fetch(ctx, apiURL, targetURL, maxTimeout, tabsTillVerify)
}

func (m *Manager) downloadVimmGame(gameID, destPath, jobID string) string {
	jar, _ := cookiejar.New(nil)
	transport := search.NewVimmTransport()
	client := &http.Client{
		Timeout:   60 * time.Second,
		Transport: transport,
		Jar:       jar,
	}
	ua := "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"

	gameURL := vimmVaultURL(m, gameID)
	origin := vimmOrigin(gameURL)
	m.jobs.Update(jobID, "detail", "Fetching game page...")

	// Share the search-side Vimm gate so downloads do not stampede the vault
	// while the scheduler is walking the wishlist.
	search.WaitVimmRateLimit()

	req, _ := http.NewRequest("GET", gameURL, nil)
	req.Header.Set("User-Agent", ua)
	resp, err := client.Do(req)
	if err != nil {
		slog.Error("Vimm fetch failed", "error", err)
		return ""
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		backoff := search.ParseRetryAfter(resp.Header.Get("Retry-After"), search.VimmDefaultBackoff())
		search.RecordRateLimited("vimm", backoff, fmt.Sprintf("HTTP 429 (retry in %ds)", int(backoff.Seconds())))
		m.jobs.UpdateMulti(jobID, map[string]interface{}{
			"status": "error",
			"error":  fmt.Sprintf("Vimm rate-limited; backing off %ds", int(backoff.Seconds())),
		})
		return ""
	}
	pageText := string(body)

	usedFlareSolverr := false
	if vimmIsChallenge(pageText) {
		apiURL, maxTimeout, tabsTillVerify := m.flareSolverrOptions()
		if apiURL != "" {
			if fitted := vimmGateTabs(pageText, tabsTillVerify); fitted != tabsTillVerify {
				slog.Info("Vimm letter index has letters without games", "game_id", gameID,
					"configured_tabs", tabsTillVerify, "tabs", fitted)
				tabsTillVerify = fitted
			}
			m.jobs.Update(jobID, "detail", "Fetching Vimm page through FlareSolverr...")
			search.WaitVimmRateLimit()
			solution, solveErr := m.fetchWithFlareSolverr(context.Background(), apiURL, gameURL, maxTimeout, tabsTillVerify)
			if solveErr != nil {
				slog.Warn("FlareSolverr could not fetch Vimm vault page", "game_id", gameID, "error", solveErr)
				m.jobs.UpdateMulti(jobID, map[string]interface{}{
					"status": "error", "error": solveErr.Error(),
				})
				return ""
			}
			// Only rendered HTML crosses this boundary. The media ID is sufficient
			// for Vimm's existing download endpoint, so solver cookies/UA are not
			// mixed into the separate direct-download session.
			pageText = solution.Response
			usedFlareSolverr = true
		}
	}
	if usedFlareSolverr && vimmIsChallenge(pageText) {
		slog.Warn("FlareSolverr returned Vimm's Turnstile page", "game_id", gameID)
		m.jobs.UpdateMulti(jobID, map[string]interface{}{
			"status": "error", "error": vimmFlareSolverrChallengeError,
		})
		return ""
	}

	if strings.Contains(pageText, "unavailable at the request of") {
		m.jobs.UpdateMulti(jobID, map[string]interface{}{
			"status": "error", "error": "Game removed by DMCA takedown",
		})
		return ""
	}

	actionURL, mediaID := parseVimmDownloadForm(pageText)
	if mediaID == "0" {
		mediaID = ""
	}
	actionURL = resolveVimmAction(gameURL, actionURL)

	if actionURL == "" || mediaID == "" {
		errMsg := "Could not find download form on Vimm"
		if vimmIsChallenge(pageText) {
			if usedFlareSolverr {
				errMsg = vimmFlareSolverrChallengeError
			} else {
				errMsg = vimmChallengeError
			}
			slog.Warn("Vimm vault page is Turnstile-gated; download form withheld", "game_id", gameID)
		} else if usedFlareSolverr {
			errMsg = "FlareSolverr returned a Vimm page without a download media ID"
		}
		m.jobs.UpdateMulti(jobID, map[string]interface{}{
			"status": "error", "error": errMsg,
		})
		return ""
	}
	slog.Info("Vimm download", "action", actionURL, "mediaId", mediaID)

	m.jobs.Update(jobID, "detail", "Starting download from Vimm...")
	if vimmDownloadPause > 0 {
		time.Sleep(vimmDownloadPause)
	}

	// Current Vimm serves the file on GET ?mediaId=; POST returns 400.
	// Use the form action host only — downloadN.vimm.net is not a real hostname.
	dlURLs := vimmDownloadURLs(actionURL, mediaID)

	// Vimm caps transfer speed, so a disc image streams for far longer than any
	// fixed client Timeout would allow. Each request instead gets a stall guard.
	streamClient := &http.Client{
		Transport: transport,
		Jar:       jar,
	}

	var dlResp *http.Response
	var guard *stallGuard
	stopStream := func() {}
	sawHTML, sawChallenge := false, false
	for _, dlURL := range dlURLs {
		ctx, g, stopGuard := newStallGuard(downloadStallTimeout)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
		req.Header.Set("User-Agent", ua)
		req.Header.Set("Referer", gameURL)
		req.Header.Set("Origin", origin)
		r, err := streamClient.Do(req)
		if err != nil {
			stopGuard()
			if g.Stalled() {
				err = fmt.Errorf("no response for %s", downloadStallTimeout)
			}
			slog.Warn("Vimm download failed", "url", dlURL, "error", err)
			continue
		}
		if vimmLooksLikeFile(r) {
			slog.Info("Vimm download started", "url", dlURL, "status", r.StatusCode)
			g.Progress()
			dlResp, guard, stopStream = r, g, stopGuard
			break
		}
		if strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "text/html") {
			sawHTML = true
			// Read a bounded slice to tell the gate apart from any other page.
			peek, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
			if vimmIsChallenge(string(peek)) {
				sawChallenge = true
			}
		}
		r.Body.Close()
		stopGuard()
		slog.Warn("Vimm download rejected", "url", dlURL, "status", r.StatusCode, "content_type", r.Header.Get("Content-Type"))
	}

	if dlResp == nil {
		errMsg := fmt.Sprintf("Vimm download server rejected request (tried %d URLs)", len(dlURLs))
		if sawHTML {
			errMsg = "Vimm returned a web page instead of a file"
		}
		if sawChallenge {
			errMsg = vimmChallengeError
		}
		m.jobs.UpdateMulti(jobID, map[string]interface{}{
			"status": "error", "error": errMsg,
		})
		return ""
	}
	defer stopStream()
	defer dlResp.Body.Close()

	total := dlResp.ContentLength
	cd := dlResp.Header.Get("Content-Disposition")
	filename := fmt.Sprintf("%s.7z", gameID)
	if fm := vimmCDFilenameRe.FindStringSubmatch(cd); fm != nil {
		filename = strings.TrimSpace(fm[1])
	}
	// The filename comes from the remote server (Content-Disposition); never let
	// it name a path outside the staging dir.
	filename = sanitizeFilename(filename)

	fp, err := safeChild(destPath, filename)
	if err != nil {
		slog.Error("Vimm rejected unsafe filename", "filename", sanitizeLog(filename))
		m.jobs.UpdateMulti(jobID, map[string]interface{}{
			"status": "error", "error": "Vimm returned an unsafe filename",
		})
		return ""
	}
	f, err := os.Create(fp)
	if err != nil {
		return ""
	}
	defer f.Close()

	downloaded := int64(0)
	buf := make([]byte, 256*1024)
	var writeErr error
	for {
		n, readErr := dlResp.Body.Read(buf)
		if n > 0 {
			guard.Progress()
			if _, writeErr = f.Write(buf[:n]); writeErr != nil {
				break
			}
			downloaded += int64(n)
			if total > 0 {
				pct := float64(downloaded) / float64(total) * 100
				m.jobs.Update(jobID, "detail",
					fmt.Sprintf("Downloading... %.1f%% (%s/%s)", pct, search.HumanSize(downloaded), search.HumanSize(total)))
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				writeErr = readErr
			}
			break
		}
	}
	// A dropped connection or full disk must not pass a truncated .7z off as a
	// finished download — it would land in the library as a complete game.
	if writeErr != nil || (total > 0 && downloaded != total) {
		os.Remove(fp)
		errMsg := fmt.Sprintf("Vimm download incomplete (%s of %s)", search.HumanSize(downloaded), search.HumanSize(total))
		if guard.Stalled() {
			errMsg = fmt.Sprintf("Vimm download stalled: no data for %s (%s of %s)",
				downloadStallTimeout, search.HumanSize(downloaded), search.HumanSize(total))
		}
		m.jobs.UpdateMulti(jobID, map[string]interface{}{
			"status": "error", "error": errMsg,
		})
		return ""
	}
	m.jobs.Update(jobID, "detail", fmt.Sprintf("Downloaded %s", search.HumanSize(downloaded)))
	return fp
}

func (m *Manager) organizeDDLFile(jobID, fp, title, platf, platSlug string, isPC bool) {
	filename := sanitizeFilename(filepath.Base(fp))
	platf, platSlug, isPC = m.resolvePlatform(jobID, fp, title, platf, platSlug, isPC)
	if isPC {
		dest := filepath.Join(m.cfg.GamesVaultPath, filename)
		if err := moveFile(fp, dest); err != nil {
			m.jobs.UpdateMulti(jobID, map[string]interface{}{
				"status": "error", "error": fmt.Sprintf("Organize failed: %v", err),
			})
			return
		}
		m.jobs.UpdateMulti(jobID, jobCompleted("Moved to GameVault"))
		writeMetadataSidecar(dest, title, platf, platSlug, isPC, "ddl")
		m.TrackInLibrary(title, platf, platSlug, isPC, dest, 0, "ddl", "ddl", "ddl:"+dest)
		m.jobs.LogActivity("download_completed", title, "DDL to GameVault", jobID, nil)
		slog.Info("DDL PC game organized", "file", sanitizeLog(filename), "dest", sanitizeLog(dest))
	} else if platSlug != "" {
		destDir := m.romDestDir(platSlug, title, filename)
		os.MkdirAll(destDir, 0755)
		dest := filepath.Join(destDir, filename)
		if err := moveFile(fp, dest); err != nil {
			m.jobs.UpdateMulti(jobID, map[string]interface{}{
				"status": "error", "error": fmt.Sprintf("Organize failed: %v", err),
			})
			return
		}
		m.jobs.UpdateMulti(jobID, jobCompleted(fmt.Sprintf("Moved to RomM (%s)", platf)))
		writeMetadataSidecar(dest, title, platf, platSlug, isPC, "ddl")
		m.TrackInLibrary(title, platf, platSlug, isPC, dest, 0, "ddl", "ddl", "ddl:"+dest)
		m.jobs.LogActivity("download_completed", title, fmt.Sprintf("DDL to %s", platf), jobID, nil)
		slog.Info("DDL ROM organized", "file", sanitizeLog(filename), "dest", sanitizeLog(dest))
		m.maybeExtractArchives(jobID, dest)
	} else {
		slog.Warn("no platform detected, left in staging", "title", sanitizeLog(title), "path", sanitizeLog(fp))
		m.jobs.UpdateMulti(jobID, jobCompleted("Downloaded (unknown platform, left in staging)"))
	}
}

// dismissArchiveShellJobs drops torrent-named shell jobs once real ROM jobs
// share the same infohash (orphan recovery used to mint these for Minerva).
func (m *Manager) dismissArchiveShellJobs(hash, torrentName string) {
	if hash == "" {
		return
	}
	hasROM := false
	var shells []string
	for _, item := range m.jobs.Items() {
		ih, _ := item.Data["info_hash"].(string)
		if !strings.EqualFold(ih, hash) {
			continue
		}
		title, _ := item.Data["title"].(string)
		if title == "" {
			continue
		}
		if strings.EqualFold(title, torrentName) || strings.EqualFold(title, "Minerva_Myrient") {
			shells = append(shells, item.ID)
			continue
		}
		hasROM = true
	}
	if !hasROM {
		return
	}
	for _, id := range shells {
		m.jobs.Delete(id)
		slog.Info("dismissed archive shell job", "job_id", id, "hash", hash)
	}
}

func (m *Manager) archivePlatformForHash(hash string) (platf, platSlug string) {
	for _, item := range m.jobs.Items() {
		ih, _ := item.Data["info_hash"].(string)
		if !strings.EqualFold(ih, hash) {
			continue
		}
		title, _ := item.Data["title"].(string)
		if title == "" || strings.EqualFold(title, "Minerva_Myrient") {
			continue
		}
		p, _ := item.Data["platform"].(string)
		s, _ := item.Data["platform_slug"].(string)
		if strings.TrimSpace(p) != "" || strings.TrimSpace(s) != "" {
			return p, s
		}
	}
	return "", ""
}

// RecoverOrphanedTorrents checks for existing game torrents and re-links them.
func (m *Manager) RecoverOrphanedTorrents() {
	if !m.cfg.HasQBittorrent() {
		slog.Info("orphan torrent recovery disabled")
		return
	}

	// Retry login for up to 60s
	for attempt := 0; attempt < 12; attempt++ {
		if m.qb.Login() {
			break
		}
		slog.Info("orphan recovery: waiting for qBit", "attempt", attempt+1)
		time.Sleep(5 * time.Second)
		if attempt == 11 {
			slog.Warn("cannot check orphaned torrents - qBit login failed after retries")
			return
		}
	}

	torrents, err := m.qb.GetTorrents(m.cfg.QBCategory)
	if err != nil {
		slog.Warn("orphan recovery: could not read the download client", "error", err)
		return
	}
	pcReleaseGroups := map[string]bool{
		"skidrow": true, "codex": true, "fitgirl": true, "dodi": true,
		"gog": true, "plaza": true, "cpy": true, "empress": true,
		"rune": true, "razordox": true, "tinyiso": true, "elamigos": true, "repack": true,
	}

	for _, t := range torrents {
		m.dismissArchiveShellJobs(t.Hash, t.Name)
		if isGenericArchiveTorrentName(t.Name) {
			platf, platSlug := m.archivePlatformForHash(t.Hash)
			m.maybeRenameArchiveTorrent(t.Hash, platf, platSlug)
		}
		// Reuse the row already tracking this torrent. Recovery is not a
		// once-per-install routine, so minting an id per pass accumulated a
		// duplicate row per torrent every time it ran.
		archive := isArchiveTorrent(t)
		jobID, known := m.jobForTorrent(t.Hash, t.Name)
		if known {
			// A finished import is terminal, and organizeGame leaves the torrent
			// seeding under a source-preserving import, so a game already in the
			// library is still in the category on the next pass. Rewriting its row
			// to completed_unorganized would put an Organize button on a game that
			// is already organized, and pressing it imports it a second time.
			if job, ok := m.jobs.Get(jobID); ok {
				if status, _ := job["status"].(string); status == "completed" {
					continue
				}
				// Archive magnets are claimed by ROM-titled jobs sharing one
				// infohash. Never rewrite those titles to the torrent name.
				title, _ := job["title"].(string)
				if title != "" && !strings.EqualFold(title, t.Name) && !isGenericArchiveTorrentName(title) {
					continue
				}
				// A row that only names the archive is a shell an earlier pass
				// minted: organizing it would import the whole shared root.
				if archive && isArchiveShellTitle(title, t.Name) {
					m.jobs.Delete(jobID)
					slog.Info("dropped archive shell job", "job_id", jobID, "torrent", sanitizeLog(t.Name))
					continue
				}
			}
		} else if m.infoHashTracked(t.Hash) {
			continue
		} else if archive {
			// A shared archive whose ROM jobs are gone (finished and cleared) is
			// left seeding: there is nothing in it for a torrent-wide job to do.
			slog.Info("orphan recovery: leaving shared archive torrent alone", "torrent", sanitizeLog(t.Name))
			continue
		} else {
			jobID = newJobID()
		}
		platf := "Unknown"
		var platSlug string
		isPC := false

		nameLower := strings.ToLower(t.Name)
		for grp := range pcReleaseGroups {
			if strings.Contains(nameLower, grp) {
				platf, platSlug, isPC = "PC", "", true
				break
			}
		}
		if !isPC {
			// The registry's title hints, the same ones import falls back on.
			if info, ok := platform.DetectPlatformFromTitle(t.Name); ok {
				platf, platSlug, isPC = info.Name, info.Slug, info.IsPC
			}
		}

		if t.Progress >= 1.0 {
			m.jobs.Set(jobID, map[string]interface{}{
				"status":        "completed_unorganized",
				"title":         t.Name,
				"info_hash":     t.Hash,
				"platform":      platf,
				"platform_slug": platSlug,
				"is_pc":         isPC,
				"error":         nil,
				"detail":        "Completed - needs organizing (use organize button)",
			})
			slog.Info("recovered completed torrent", "name", t.Name)
		} else {
			m.jobs.Set(jobID, map[string]interface{}{
				"status":        "downloading",
				"title":         t.Name,
				"info_hash":     t.Hash,
				"platform":      platf,
				"platform_slug": platSlug,
				"is_pc":         isPC,
				"error":         nil,
				"detail":        "Recovered - watching download...",
			})
			go m.watchGameTorrent(jobID, t.Hash, t.Name, platf, platSlug, isPC)
			slog.Info("recovered in-progress torrent", "name", t.Name, "progress", fmt.Sprintf("%.0f%%", t.Progress*100))
		}
	}
	m.RecoverActiveTorrentJobs()
}

func (m *Manager) maybeExtractArchives(jobID, dest string) {
	settings := m.LoadSettings()
	if !settings.ExtractArchives {
		return
	}
	target := dest
	fi, err := os.Stat(dest)
	if err != nil {
		return
	}
	if !fi.IsDir() {
		target = filepath.Dir(dest)
	}
	extracted := extractArchives(target)
	if len(extracted) > 0 {
		job, ok := m.jobs.Get(jobID)
		if ok {
			detail, _ := job["detail"].(string)
			m.jobs.Update(jobID, "detail", fmt.Sprintf("%s (extracted %d archive(s))", detail, len(extracted)))
		}
		slog.Info("extracted archives", "count", len(extracted))
	}
}

func extractArchives(directory string) []string {
	var extracted []string
	patterns := []string{"*.rar", "*.RAR", "*.zip", "*.ZIP", "*.7z"}
	for _, pattern := range patterns {
		matches, _ := filepath.Glob(filepath.Join(directory, pattern))
		for _, archive := range matches {
			extractDir := archive + ".extracted"
			if pathExists(extractDir) {
				continue
			}
			os.MkdirAll(extractDir, 0755)
			ext := strings.ToLower(filepath.Ext(archive))

			var cmd *exec.Cmd
			if ext == ".rar" {
				cmd = exec.Command("unrar", "x", "-o+", "-y", archive, extractDir+"/")
			} else {
				cmd = exec.Command("7z", "x", fmt.Sprintf("-o%s", extractDir), "-y", archive)
			}
			if err := cmd.Run(); err != nil {
				slog.Warn("extraction failed", "archive", sanitizeLog(filepath.Base(archive)), "error", err)
				os.RemoveAll(extractDir)
				continue
			}
			extracted = append(extracted, archive)
			slog.Info("extracted archive", "name", sanitizeLog(filepath.Base(archive)))
		}
	}

	// Recurse into subdirectories
	entries, _ := os.ReadDir(directory)
	for _, e := range entries {
		if e.IsDir() && !strings.HasSuffix(e.Name(), ".extracted") {
			sub, err := safeChild(directory, e.Name())
			if err != nil {
				continue
			}
			extracted = append(extracted, extractArchives(sub)...)
		}
	}
	return extracted
}

func writeMetadataSidecar(destPath, title, platf, platSlug string, isPC bool, sourceType string, extras ...map[string]interface{}) {
	meta := map[string]interface{}{
		"title":         title,
		"platform":      platf,
		"platform_slug": platSlug,
		"is_pc":         isPC,
		"source":        sourceType,
		"organized_at":  time.Now().UTC().Format(time.RFC3339),
	}
	for _, extra := range extras {
		for k, v := range extra {
			meta[k] = v
		}
	}
	data, _ := json.MarshalIndent(meta, "", "  ")
	var sidecar string
	fi, err := os.Stat(destPath)
	if err == nil && fi.IsDir() {
		sidecar = filepath.Join(destPath, ".gamarr.json")
	} else {
		sidecar = destPath + ".gamarr.json"
	}
	if err := os.WriteFile(sidecar, data, 0644); err != nil {
		slog.Warn("failed to write metadata sidecar", "error", err)
	}
}

// moveFile moves a file, falling back to copy+delete for cross-device moves.
func moveFile(src, dest string) error { return fileops.MoveFile(src, dest) }

// moveContent moves a file or directory tree. Content Gamarr fetched itself
// (DDL, Usenet) moves: nothing is seeding it, so leaving the staging copy behind
// would just leak disk. Torrent content goes through Manager.importContent,
// which honors the configured import mode. The one exception is a Usenet PC
// download written to the vault as an archive, which cannot move bytes and so
// leaves the staging copy for a layer that can confirm the archive is safe.
func moveContent(src, dest string) error { return fileops.MoveContent(src, dest) }

func copyFile(src, dest string) error { return fileops.CopyFile(src, dest) }

// importOptions resolves the import strategy for a torrent import. The
// runtime setting wins so the mode can be changed from the UI without a
// restart; the environment default applies when it is unset.
func (m *Manager) importOptions() fileops.Options {
	mode := m.effectiveImportMode()
	if s := m.LoadSettings(); s != nil {
		if parsed, err := fileops.ParseMode(s.ImportMode); err == nil && parsed.Valid() {
			mode = parsed
		}
	}
	return fileops.Options{Mode: mode, HardlinkFallback: m.cfg.ImportHardlinkFallback}
}

// importContent places completed torrent content into the library and returns
// the mode it used, so the caller knows whether the source survived — that is,
// whether the torrent can be left seeding.
func (m *Manager) importContent(src, dest string) (fileops.Mode, error) {
	opt := m.importOptions()
	return opt.Mode, fileImport(src, dest, opt)
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// LoadSettings loads settings from disk. Fields the stored file does not
// carry — including settings written before import modes existed — fall back
// to the environment configuration, so the API always reports the mode that
// imports will actually use.
func (m *Manager) LoadSettings() *Settings {
	defaults := func() *Settings {
		archive := m.cfg.VaultArchiveEnabled
		return &Settings{
			ExtractArchives:     m.cfg.ExtractArchives,
			ImportMode:          string(m.effectiveImportMode()),
			VaultArchiveEnabled: &archive,
		}
	}
	settingsFile := filepath.Join(m.cfg.DataDir, "settings.json")
	data, err := os.ReadFile(settingsFile)
	if err != nil {
		return defaults()
	}
	var s Settings
	if err := json.Unmarshal(data, &s); err != nil {
		return defaults()
	}
	if mode, err := fileops.ParseMode(s.ImportMode); err != nil || s.ImportMode == "" {
		s.ImportMode = string(m.effectiveImportMode())
	} else {
		s.ImportMode = string(mode)
	}
	if s.VaultArchiveEnabled == nil {
		archive := m.cfg.VaultArchiveEnabled
		s.VaultArchiveEnabled = &archive
	}
	return &s
}

// vaultArchiveEnabled reports whether a PC game is written to the vault as one
// archive. The runtime setting wins so it can be changed from the UI without a
// restart; the environment default applies when it is unset.
func (m *Manager) vaultArchiveEnabled() bool {
	if s := m.LoadSettings(); s != nil && s.VaultArchiveEnabled != nil {
		return *s.VaultArchiveEnabled
	}
	return m.cfg.VaultArchiveEnabled
}

// effectiveImportMode is the configured default, guarding against a zero
// value on a hand-built Config.
func (m *Manager) effectiveImportMode() fileops.Mode {
	if m.cfg.ImportMode.Valid() {
		return m.cfg.ImportMode
	}
	return fileops.ModeMove
}

// SaveSettings saves settings to disk.
func (m *Manager) SaveSettings(s *Settings) {
	os.MkdirAll(m.cfg.DataDir, 0755)
	data, _ := json.MarshalIndent(s, "", "  ")
	os.WriteFile(filepath.Join(m.cfg.DataDir, "settings.json"), data, 0644)
}

// Settings for download behavior.
type Settings struct {
	ExtractArchives bool `json:"extract_archives"`
	// ImportMode overrides IMPORT_MODE at runtime. Empty means "follow the
	// environment default".
	ImportMode string `json:"import_mode"`
	// VaultArchiveEnabled overrides VAULT_ARCHIVE_ENABLED at runtime. A pointer
	// so an absent value is not the same as a stored false, which is what keeps
	// a settings file written before this option existed from turning archiving
	// off for an install that set the environment variable.
	VaultArchiveEnabled *bool `json:"vault_archive_enabled"`
}

// DDL source management

func (m *Manager) LoadDDLSources() []map[string]interface{} {
	fp := filepath.Join(m.cfg.DataDir, "ddl_sources.json")
	data, err := os.ReadFile(fp)
	if err != nil {
		return nil
	}
	var sources []map[string]interface{}
	json.Unmarshal(data, &sources)
	return sources
}

func (m *Manager) SaveDDLSources(sources []map[string]interface{}) {
	os.MkdirAll(m.cfg.DataDir, 0755)
	data, _ := json.MarshalIndent(sources, "", "  ")
	os.WriteFile(filepath.Join(m.cfg.DataDir, "ddl_sources.json"), data, 0644)
}
