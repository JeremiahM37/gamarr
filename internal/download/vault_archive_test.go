package download

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gamarr/internal/fileops"
	"gamarr/internal/qbit"
)

// tarEntries returns a vault archive's contents keyed by entry name. Asserting
// the archive merely exists cannot tell "archived the download" from "archived
// nothing", and on the usenet path the second one deletes the download.
func tarEntries(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()

	out := map[string]string{}
	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read tar %s: %v", path, err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read entry %s: %v", hdr.Name, err)
		}
		out[hdr.Name] = string(body)
	}
	return out
}

// irregularTree builds a source dir whose first entry archives cleanly and
// whose second fails, so Archive errors after bytes have been written.
func irregularTree(t *testing.T, dir string) {
	t.Helper()
	writeFileT(t, filepath.Join(dir, "a-payload.bin"), []byte(strings.Repeat("PAYLOAD!", 8192)))
	if err := os.Symlink(filepath.Join(dir, "a-payload.bin"), filepath.Join(dir, "zz-link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
}

// GameVault indexes one file per game, so a repack folder has to reach the
// vault as a single tar rather than as the folder the torrent named.
func TestOrganizeGameArchivesVaultFolder(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	cfg.ImportMode = fileops.ModeCopy
	jobs := newTestJobs(t)

	content := filepath.Join(t.TempDir(), "007 First Light (2025)")
	writeFileT(t, filepath.Join(content, "setup.exe"), []byte("installer"))
	writeFileT(t, filepath.Join(content, "fg-01.bin"), []byte("payload"))

	qm := newQbitMock(t)
	m := New(cfg, jobs, qm.client())
	jobID := newJobID()
	jobs.Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	torrent := &qbit.Torrent{Name: "007 First Light (2025)", Hash: "h1", ContentPath: content}
	m.organizeGame(jobID, torrent, "PC", "", true, 1)

	dest := filepath.Join(cfg.GamesVaultPath, "007 First Light (2025).tar")
	got := tarEntries(t, dest)
	if got["setup.exe"] != "installer" || got["fg-01.bin"] != "payload" {
		t.Errorf("archive contents = %v, want both source files", got)
	}
	if pathExists(filepath.Join(cfg.GamesVaultPath, "007 First Light (2025)")) {
		t.Error("the folder was written to the vault as well as the archive")
	}
	if !m.Jobs().LibraryHasSourceID("torrent:h1") {
		t.Error("archive was not tracked in the library")
	}

	// Writing the archive never touches the source, and under a preserving mode
	// nothing downstream takes it either.
	if !pathExists(filepath.Join(content, "fg-01.bin")) {
		t.Error("archiving destroyed the source")
	}
	for _, call := range qm.deleteCalls() {
		if call.deleteFiles {
			t.Errorf("torrent %s was deleted with its data after an archive import", call.hash)
		}
	}
}

func TestOrganizeNZBArchivesVaultFolder(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	m := New(cfg, newTestJobs(t), nil)
	jobID := newJobID()
	m.Jobs().Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	storage := filepath.Join(t.TempDir(), "PC Game")
	writeFileT(t, filepath.Join(storage, "setup.exe"), []byte("installer"))
	writeFileT(t, filepath.Join(storage, "data", "fg-01.bin"), []byte("payload"))

	m.organizeNZBDownload(jobID, storage, "PC Game", "PC", "", true)

	// The whole string, not a substring: the archive branch leaves the download
	// in place, so claiming a move is wrong and only the verb says which
	// happened.
	job, _ := m.Jobs().Get(jobID)
	if detail, _ := job["detail"].(string); detail != "Copied to GameVault" {
		t.Errorf("detail = %q, want %q", detail, "Copied to GameVault")
	}

	// Read the archive rather than assert it exists: that is the only assertion
	// separating a real import from one that archived nothing.
	got := tarEntries(t, filepath.Join(cfg.GamesVaultPath, "PC Game.tar"))
	if got["setup.exe"] != "installer" || got["data/fg-01.bin"] != "payload" {
		t.Errorf("archive contents = %v, want both source files", got)
	}
	// A write to the vault reaches the mount's cache, not the remote behind it,
	// so nothing here can tell whether the archive is safe. The download copy
	// stays for a layer that can read the remote to release.
	if !pathExists(filepath.Join(storage, "setup.exe")) {
		t.Error("the download copy was removed on the strength of a local write")
	}
}

// libraryPathFor returns the FilePath the library recorded for a source ID.
func libraryPathFor(t *testing.T, m *Manager, sourceID string) string {
	t.Helper()
	for _, item := range m.Jobs().RecentLibraryItems(50) {
		if item.SourceID == sourceID {
			return item.FilePath
		}
	}
	t.Fatalf("no library row for %q", sourceID)
	return ""
}

// A restart can lose the job update after the archive landed. Re-running
// organize has to finish the job by replacing the archive from the download
// that is still there: otherwise every retry reports the same failure and the
// only way out is deleting the archive by hand.
func TestOrganizeGameCompletesWhenTheArchiveIsAlreadyThere(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	jobs := newTestJobs(t)

	content := filepath.Join(t.TempDir(), "Recovered Game")
	writeFileT(t, filepath.Join(content, "setup.exe"), []byte("installer"))
	writeFileT(t, filepath.Join(content, "fg-01.bin"), []byte(strings.Repeat("payload", 512)))

	// A real archive of this content, not a stand-in: the import has to
	// replace that tar rather than mistake any file at the name for its own.
	staged := filepath.Join(t.TempDir(), "staged.tar")
	if err := fileops.Archive(content, staged, nil); err != nil {
		t.Fatalf("build fixture archive: %v", err)
	}
	published := filepath.Join(cfg.GamesVaultPath, "Recovered Game.tar")
	if err := os.Rename(staged, published); err != nil {
		t.Fatalf("place fixture archive: %v", err)
	}

	qm := newQbitMock(t)
	m := New(cfg, jobs, qm.client())
	jobID := newJobID()
	jobs.Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	m.organizeGame(jobID, &qbit.Torrent{Name: "Recovered Game", Hash: "h9", ContentPath: content}, "PC", "", true, 1)

	job, _ := jobs.Get(jobID)
	if status, _ := job["status"].(string); status != "completed" {
		t.Errorf("status = %q, want completed (job=%v)", status, job)
	}
	// The row has to point at something that exists. A path nothing wrote reads
	// as a stored game to whatever releases the download copy.
	recorded := libraryPathFor(t, m, "torrent:h9")
	if _, err := os.Stat(recorded); err != nil {
		t.Errorf("library row FilePath %q does not exist: %v", recorded, err)
	}
	if recorded != published {
		t.Errorf("library row FilePath = %q, want the archive at %q", recorded, published)
	}
	for _, call := range qm.deleteCalls() {
		if call.deleteFiles {
			t.Errorf("torrent %s was deleted with its data", call.hash)
		}
	}
}

// partialsIn lists abandoned archive partials in dir. The pattern hides them
// behind a leading dot, so nothing short of a full listing can see the leak.
func partialsIn(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	var names []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".partial") {
			names = append(names, e.Name())
		}
	}
	return names
}

// A new release of a game already in the vault replaces the archive in place.
// The earlier build can be larger than the new download's wanted set, which is
// how a size check came to accept the old tar as this import: the job completed
// and the sidecar named the new release while the old build stayed in the
// library.
func TestOrganizeGameReplacesAnExistingArchiveWithTheNewBuild(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	jobs := newTestJobs(t)

	// A real archive of a larger tree, so an occupant that merely covers the
	// new payload is what a size check would accept without writing anything.
	oldSrc := filepath.Join(t.TempDir(), "Game")
	writeFileT(t, filepath.Join(oldSrc, "setup.exe"), []byte(strings.Repeat("old build", 8192)))
	dest := filepath.Join(cfg.GamesVaultPath, "Game.tar")
	if err := fileops.Archive(oldSrc, dest, nil); err != nil {
		t.Fatalf("build fixture archive: %v", err)
	}
	writeFileT(t, dest+".gamarr.json", []byte(`{"title":"Old Build"}`))

	content := filepath.Join(t.TempDir(), "Game")
	writeFileT(t, filepath.Join(content, "setup.exe"), []byte("new installer"))
	fragment := strings.Repeat("deselected", 4096)
	writeFileT(t, filepath.Join(content, "fg-02.bin.!qB"), []byte(fragment))

	qm := newQbitMock(t)
	qm.setFiles([]qbit.TorrentFile{
		{Name: "Game/setup.exe", Size: int64(len("new installer")), Priority: 1},
		{Name: "Game/fg-02.bin.!qB", Size: int64(len(fragment)), Priority: 0},
	})
	m := New(cfg, jobs, qm.client())
	jobID := newJobID()
	jobs.Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	m.organizeGame(jobID, &qbit.Torrent{Name: "God of War III Remastered", Hash: "h-replace", ContentPath: content}, "PC", "", true, 1)

	job, _ := jobs.Get(jobID)
	if status, _ := job["status"].(string); status != "completed" {
		t.Fatalf("status = %q, want completed (job=%v)", status, job)
	}
	got := tarEntries(t, dest)
	if got["setup.exe"] != "new installer" {
		t.Errorf("archive holds %q, want the new build", got["setup.exe"])
	}
	if _, ok := got["fg-02.bin.!qB"]; ok {
		t.Error("the deselected fragment was archived")
	}

	var meta map[string]interface{}
	data, err := os.ReadFile(dest + ".gamarr.json")
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		t.Fatalf("parse sidecar: %v", err)
	}
	if meta["title"] != "God of War III Remastered" {
		t.Errorf("sidecar title = %v, want the new release", meta["title"])
	}

	if left := partialsIn(t, cfg.GamesVaultPath); len(left) > 0 {
		t.Errorf("left temp archives behind: %v", left)
	}
}

// A replacement that fails partway never touches the published archive. The
// rename is the only step that replaces it, so the earlier build stays.
func TestOrganizeGameFailedReplacementLeavesTheOldArchive(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	jobs := newTestJobs(t)

	oldSrc := filepath.Join(t.TempDir(), "Game")
	writeFileT(t, filepath.Join(oldSrc, "setup.exe"), []byte(strings.Repeat("old build", 8192)))
	dest := filepath.Join(cfg.GamesVaultPath, "Game.tar")
	if err := fileops.Archive(oldSrc, dest, nil); err != nil {
		t.Fatalf("build fixture archive: %v", err)
	}

	// The new tree fails after the first entry is written, so the partial holds
	// bytes by the time the archive gives up.
	content := filepath.Join(t.TempDir(), "Game")
	irregularTree(t, content)

	qm := newQbitMock(t)
	m := New(cfg, jobs, qm.client())
	jobID := newJobID()
	jobs.Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	m.organizeGame(jobID, &qbit.Torrent{Name: "Game", Hash: "h-replace-fail", ContentPath: content}, "PC", "", true, 1)

	job, _ := jobs.Get(jobID)
	if status, _ := job["status"].(string); status != "error" {
		t.Errorf("status = %q, want error (job=%v)", status, job)
	}
	if got := tarEntries(t, dest)["setup.exe"]; got != strings.Repeat("old build", 8192) {
		t.Errorf("archive no longer holds the old build (len %d)", len(got))
	}
	if m.Jobs().LibraryHasSourceID("torrent:h-replace-fail") {
		t.Error("filed a library row for an import that failed")
	}
	if left := partialsIn(t, cfg.GamesVaultPath); len(left) > 0 {
		t.Errorf("left temp archives behind: %v", left)
	}
}

// The bug this fixes: an archive import reported a copy whatever IMPORT_MODE
// said, so a user who asked for move kept the torrent and its files forever. An
// archive holds the whole download, so move means move.
func TestArchiveImportHonoursMoveMode(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	cfg.ImportMode = fileops.ModeMove

	content := filepath.Join(t.TempDir(), "Moved Game")
	writeFileT(t, filepath.Join(content, "setup.exe"), []byte("installer"))
	writeFileT(t, filepath.Join(content, "fg-01.bin"), []byte(strings.Repeat("payload", 512)))

	qm := newQbitMock(t)
	// A torrent the client can be asked about: dropping the download rests on
	// checking the archive against the selection, so a hash whose file list
	// does not read is deliberately not enough to move.
	qm.setFiles([]qbit.TorrentFile{
		{Name: "Moved Game/setup.exe", Size: int64(len("installer")), Priority: 1},
		{Name: "Moved Game/fg-01.bin", Size: int64(len(strings.Repeat("payload", 512))), Priority: 1},
	})
	m := New(cfg, newTestJobs(t), qm.client())
	jobID := newJobID()
	m.Jobs().Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	m.organizeGame(jobID, &qbit.Torrent{Name: "Moved Game", Hash: "mv1", ContentPath: content}, "PC", "", true, 1)

	if got := tarEntries(t, filepath.Join(cfg.GamesVaultPath, "Moved Game.tar")); got["setup.exe"] != "installer" {
		t.Fatalf("archive contents = %v, want the source files", got)
	}
	calls := qm.deleteCalls()
	if len(calls) != 1 {
		t.Fatalf("delete calls = %+v, want exactly one", calls)
	}
	if calls[0].hash != "mv1" || !calls[0].deleteFiles {
		t.Errorf("delete call = %+v, want mv1 with deleteFiles=true", calls[0])
	}
}

// An archive is written rather than linked, so the job feed has to say copied
// whatever preserving mode is configured. Reporting "Hardlinked" for a tar with
// nothing linked anywhere is the claim importDetail exists to prevent.
func TestArchiveImportReportsACopyUnderPreservingModes(t *testing.T) {
	for _, mode := range []fileops.Mode{fileops.ModeHardlink, fileops.ModeSymlink, fileops.ModeCopy} {
		t.Run(string(mode), func(t *testing.T) {
			cfg := newTestConfig(t)
			cfg.VaultArchiveEnabled = true
			cfg.ImportMode = mode
			m := New(cfg, newTestJobs(t), newQbitMock(t).client())

			content := filepath.Join(t.TempDir(), "Verb Game")
			writeFileT(t, filepath.Join(content, "setup.exe"), []byte("installer"))
			jobID := newJobID()
			m.Jobs().Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

			m.organizeGame(jobID, &qbit.Torrent{Name: "Verb Game", Hash: "vb1", ContentPath: content}, "PC", "", true, 1)

			job, _ := m.Jobs().Get(jobID)
			if detail, _ := job["detail"].(string); detail != "Copied to GameVault" {
				t.Errorf("detail = %q, want %q", detail, "Copied to GameVault")
			}
		})
	}
}

// The archive is the only thing that authorises dropping the download, so a
// verify that fails has to keep it even under move.
func TestArchiveImportKeepsTheDownloadWhenVerifyFails(t *testing.T) {
	verifyArchive = func(string, string, fileops.WantedFiles) error {
		return errors.New("cannot read the published archive")
	}
	t.Cleanup(func() { verifyArchive = fileops.VerifyArchive })

	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	cfg.ImportMode = fileops.ModeMove
	qm := newQbitMock(t)
	m := New(cfg, newTestJobs(t), qm.client())

	content := filepath.Join(t.TempDir(), "Unverified Game")
	writeFileT(t, filepath.Join(content, "setup.exe"), []byte("installer"))
	jobID := newJobID()
	m.Jobs().Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	m.organizeGame(jobID, &qbit.Torrent{Name: "Unverified Game", Hash: "uv1", ContentPath: content}, "PC", "", true, 1)

	for _, call := range qm.deleteCalls() {
		if call.deleteFiles {
			t.Errorf("torrent %s was deleted with its data on an archive that failed verification", call.hash)
		}
	}
	if !pathExists(filepath.Join(content, "setup.exe")) {
		t.Error("the download was dropped on an archive that failed verification")
	}
}

// A re-grab replaces the archive rather than adopting the occupant. With no
// file list the import cannot verify what it wrote, so under move it has to
// keep the download: an unverified archive is not proof the build is stored.
func TestArchiveAlreadyInVaultKeepsTheDownload(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	cfg.ImportMode = fileops.ModeMove

	content := filepath.Join(t.TempDir(), "Stored Game")
	writeFileT(t, filepath.Join(content, "setup.exe"), []byte("installer"))
	writeFileT(t, filepath.Join(content, "fg-01.bin"), []byte(strings.Repeat("payload", 512)))

	// A real archive of this content, so the accept rests on the census rather
	// than on something merely sitting at the name.
	staged := filepath.Join(t.TempDir(), "staged.tar")
	if err := fileops.Archive(content, staged, nil); err != nil {
		t.Fatalf("build fixture archive: %v", err)
	}
	if err := os.Rename(staged, filepath.Join(cfg.GamesVaultPath, "Stored Game.tar")); err != nil {
		t.Fatalf("place fixture archive: %v", err)
	}

	qm := newQbitMock(t)
	m := New(cfg, newTestJobs(t), qm.client())
	jobID := newJobID()
	m.Jobs().Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	m.organizeGame(jobID, &qbit.Torrent{Name: "Stored Game", Hash: "st1", ContentPath: content}, "PC", "", true, 1)

	for _, call := range qm.deleteCalls() {
		if call.deleteFiles {
			t.Errorf("torrent %s was deleted with its data against an archive this import did not write", call.hash)
		}
	}
	if !pathExists(filepath.Join(content, "fg-01.bin")) {
		t.Error("the download was dropped against an archive this import did not write")
	}
}

// The stored setting outranks VAULT_ARCHIVE_ENABLED, and a settings file
// written before the option existed leaves the environment default alone.
// Without that last part, upgrading turns archiving off for every install that
// set the variable.
func TestVaultArchiveSettingOverridesEnvDefault(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	m := New(cfg, newTestJobs(t), nil)

	if !m.vaultArchiveEnabled() {
		t.Error("with nothing stored, the environment default should apply")
	}

	writeFileT(t, filepath.Join(cfg.DataDir, "settings.json"), []byte(`{"import_mode":"copy"}`))
	if !m.vaultArchiveEnabled() {
		t.Error("a settings file without the key turned archiving off")
	}
	// The settings API serialises this, so an unresolved value renders the
	// checkbox unchecked while archiving is actually on.
	if v := m.LoadSettings().VaultArchiveEnabled; v == nil || !*v {
		t.Errorf("LoadSettings reported %v for a legacy settings file, want the effective value", v)
	}

	off := false
	m.SaveSettings(&Settings{VaultArchiveEnabled: &off})
	if m.vaultArchiveEnabled() {
		t.Error("a stored false should outrank the environment default")
	}
}

// The setting has to reach the import, not just the settings API.
func TestVaultArchiveSettingDrivesTheImport(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	cfg.ImportMode = fileops.ModeCopy
	m := New(cfg, newTestJobs(t), newQbitMock(t).client())
	off := false
	m.SaveSettings(&Settings{VaultArchiveEnabled: &off})

	content := filepath.Join(t.TempDir(), "Setting Game")
	writeFileT(t, filepath.Join(content, "setup.exe"), []byte("installer"))
	jobID := newJobID()
	m.Jobs().Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	m.organizeGame(jobID, &qbit.Torrent{Name: "Setting Game", Hash: "vs1", ContentPath: content}, "PC", "", true, 1)

	if pathExists(filepath.Join(cfg.GamesVaultPath, "Setting Game.tar")) {
		t.Error("archived despite the stored setting being off")
	}
	if !pathExists(filepath.Join(cfg.GamesVaultPath, "Setting Game", "setup.exe")) {
		t.Error("not imported as a folder with archiving off")
	}
}

// The usenet path reads the setting through the same accessor, and it is a
// separate call site: a torrent-path test cannot tell whether this one was
// converted.
func TestVaultArchiveSettingDrivesTheNZBImport(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	m := New(cfg, newTestJobs(t), nil)
	off := false
	m.SaveSettings(&Settings{VaultArchiveEnabled: &off})

	storage := filepath.Join(t.TempDir(), "NZB Game")
	writeFileT(t, filepath.Join(storage, "setup.exe"), []byte("installer"))
	jobID := newJobID()
	m.Jobs().Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	m.organizeNZBDownload(jobID, storage, "NZB Game", "PC", "", true)

	if pathExists(filepath.Join(cfg.GamesVaultPath, "NZB Game.tar")) {
		t.Error("archived despite the stored setting being off")
	}
	if !pathExists(filepath.Join(cfg.GamesVaultPath, "NZB Game", "setup.exe")) {
		t.Error("not imported as a folder with archiving off")
	}
}

// The accepted path has to be the occupant, not the name this import would have
// written, and those two only differ when the vault holds the un-suffixed name.
// An earlier single-file import of the same game lands exactly there, so a
// folder-shaped release arriving later separates them.
func TestOrganizeGameReportsTheOccupantNotTheArchiveName(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	jobs := newTestJobs(t)

	content := filepath.Join(t.TempDir(), "Game")
	writeFileT(t, filepath.Join(content, "setup.exe"), []byte("installer"))

	// A regular file at the un-suffixed name, large enough to pass as this game.
	occupant := filepath.Join(cfg.GamesVaultPath, "Game")
	writeFileT(t, occupant, []byte(strings.Repeat("earlier single-file import", 64)))

	qm := newQbitMock(t)
	m := New(cfg, jobs, qm.client())
	jobID := newJobID()
	jobs.Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	m.organizeGame(jobID, &qbit.Torrent{Name: "Game", Hash: "h7", ContentPath: content}, "PC", "", true, 1)

	job, _ := jobs.Get(jobID)
	if status, _ := job["status"].(string); status != "completed" {
		t.Fatalf("status = %q, want completed (job=%v)", status, job)
	}
	recorded := libraryPathFor(t, m, "torrent:h7")
	if recorded != occupant {
		t.Errorf("library row FilePath = %q, want the occupant %q", recorded, occupant)
	}
	if _, err := os.Stat(recorded); err != nil {
		t.Errorf("library row FilePath %q does not exist: %v", recorded, err)
	}
	if pathExists(filepath.Join(cfg.GamesVaultPath, "Game.tar")) {
		t.Error("reported a .tar the import never wrote")
	}
}

// A folder from an earlier unarchived import is the same game in the other
// layout, not this import's destination: writing the tar beside it stores the
// game twice at full size.
func TestOrganizeGameRefusesAFolderFromAnUnarchivedImport(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	jobs := newTestJobs(t)
	writeFileT(t, filepath.Join(cfg.GamesVaultPath, "Game", "setup.exe"), []byte("old"))

	content := filepath.Join(t.TempDir(), "Game")
	writeFileT(t, filepath.Join(content, "setup.exe"), []byte(strings.Repeat("installer", 4096)))

	qm := newQbitMock(t)
	m := New(cfg, jobs, qm.client())
	jobID := newJobID()
	jobs.Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	m.organizeGame(jobID, &qbit.Torrent{Name: "Game", Hash: "hx", ContentPath: content}, "PC", "", true, 1)

	job, _ := jobs.Get(jobID)
	if status, _ := job["status"].(string); status != "error" {
		t.Errorf("status = %q, want error (job=%v)", status, job)
	}
	if m.Jobs().LibraryHasSourceID("torrent:hx") {
		t.Error("filed a library row for content that was never stored")
	}
	if pathExists(filepath.Join(cfg.GamesVaultPath, "Game.tar")) {
		t.Error("stored the same game a second time, as an archive beside the folder")
	}
}

// Occupancy has to hold in both flag states. With the flag off the plain import
// path used to write the folder beside an existing archive, storing one game
// twice at full size under a single title.
func TestOrganizeGameDoesNotStoreTwiceWithArchiveOff(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = false
	jobs := newTestJobs(t)

	content := filepath.Join(t.TempDir(), "Game")
	writeFileT(t, filepath.Join(content, "setup.exe"), []byte("installer"))
	writeFileT(t, filepath.Join(cfg.GamesVaultPath, "Game.tar"), []byte(strings.Repeat("archived earlier", 64)))

	qm := newQbitMock(t)
	m := New(cfg, jobs, qm.client())
	jobID := newJobID()
	jobs.Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	m.organizeGame(jobID, &qbit.Torrent{Name: "Game", Hash: "h8", ContentPath: content}, "PC", "", true, 1)

	if pathExists(filepath.Join(cfg.GamesVaultPath, "Game")) {
		t.Error("stored the game a second time as a folder beside the archive")
	}
	entries, err := os.ReadDir(cfg.GamesVaultPath)
	if err != nil {
		t.Fatalf("read vault: %v", err)
	}
	var stored []string
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".gamarr.json") {
			stored = append(stored, e.Name())
		}
	}
	if len(stored) != 1 || stored[0] != "Game.tar" {
		t.Errorf("vault holds %v, want only the archive already there", stored)
	}
}

// Staging may only go once the whole download is in the tar. A failure partway
// through has to leave the download intact.
func TestOrganizeNZBKeepsStagingWhenArchiveFails(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	m := New(cfg, newTestJobs(t), nil)
	jobID := newJobID()
	m.Jobs().Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	storage := filepath.Join(t.TempDir(), "PC Game")
	irregularTree(t, storage)

	m.organizeNZBDownload(jobID, storage, "PC Game", "PC", "", true)

	job, _ := m.Jobs().Get(jobID)
	if status, _ := job["status"].(string); status != "error" {
		t.Errorf("status = %q, want error (job=%v)", status, job)
	}
	if !pathExists(filepath.Join(storage, "a-payload.bin")) {
		t.Error("a failed archive removed the staging copy")
	}
	if pathExists(filepath.Join(cfg.GamesVaultPath, "PC Game.tar")) {
		t.Error("a failed archive was published to the vault")
	}
}

// The usenet path takes the same decision as the torrent path: an archive
// already at the destination is replaced, so a lost job update finishes the
// import instead of turning it into a permanent failure.
func TestOrganizeNZBCompletesWhenTheArchiveIsAlreadyThere(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	m := New(cfg, newTestJobs(t), nil)
	jobID := newJobID()
	m.Jobs().Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	storage := filepath.Join(t.TempDir(), "PC Game")
	writeFileT(t, filepath.Join(storage, "setup.exe"), []byte("installer"))
	writeFileT(t, filepath.Join(storage, "fg-01.bin"), []byte(strings.Repeat("payload", 512)))

	staged := filepath.Join(t.TempDir(), "staged.tar")
	if err := fileops.Archive(storage, staged, nil); err != nil {
		t.Fatalf("build fixture archive: %v", err)
	}
	published := filepath.Join(cfg.GamesVaultPath, "PC Game.tar")
	if err := os.Rename(staged, published); err != nil {
		t.Fatalf("place fixture archive: %v", err)
	}

	m.organizeNZBDownload(jobID, storage, "PC Game", "PC", "", true)

	job, _ := m.Jobs().Get(jobID)
	if status, _ := job["status"].(string); status != "completed" {
		t.Errorf("status = %q, want completed (job=%v)", status, job)
	}
	if !m.Jobs().LibraryHasSourceID("nzb:" + published) {
		t.Error("the already-published archive was not tracked in the library")
	}
}

// The Usenet path replaces an earlier build the same way. A leftover that a
// size check would have refused is exactly what an atomic replace is for.
func TestOrganizeNZBReplacesAnExistingArchive(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	m := New(cfg, newTestJobs(t), nil)
	jobID := newJobID()
	m.Jobs().Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	storage := filepath.Join(t.TempDir(), "PC Game")
	writeFileT(t, filepath.Join(storage, "setup.exe"), []byte(strings.Repeat("installer", 4096)))
	dest := filepath.Join(cfg.GamesVaultPath, "PC Game.tar")
	writeFileT(t, dest, []byte("a leftover too short to be an archive of this download"))

	m.organizeNZBDownload(jobID, storage, "PC Game", "PC", "", true)

	job, _ := m.Jobs().Get(jobID)
	if status, _ := job["status"].(string); status != "completed" {
		t.Fatalf("status = %q, want completed (job=%v)", status, job)
	}
	if got := tarEntries(t, dest)["setup.exe"]; got != strings.Repeat("installer", 4096) {
		t.Errorf("archive holds %d bytes, want the new build", len(got))
	}
	if !m.Jobs().LibraryHasSourceID("nzb:" + dest) {
		t.Error("the replaced archive was not tracked in the library")
	}
	if !pathExists(filepath.Join(storage, "setup.exe")) {
		t.Error("the download was not left in place")
	}
	if left := partialsIn(t, cfg.GamesVaultPath); len(left) > 0 {
		t.Errorf("left temp archives behind: %v", left)
	}
}

// The ROM library needs the raw file: RomM cannot read a tar and GameVault
// never sees that tree, so the option must not reach it.
func TestOrganizeNZBNeverArchivesROMs(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	m := New(cfg, newTestJobs(t), nil)
	jobID := newJobID()
	m.Jobs().Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	storage := filepath.Join(t.TempDir(), "Rom Game")
	writeFileT(t, filepath.Join(storage, "rom.sfc"), []byte("x"))

	m.organizeNZBDownload(jobID, storage, "Rom Game", "SNES", "snes", false)

	if !pathExists(filepath.Join(cfg.GamesRomsPath, "snes", "Rom Game", "rom.sfc")) {
		t.Error("ROM not imported as a raw file")
	}
	if pathExists(filepath.Join(cfg.GamesRomsPath, "snes", "Rom Game.tar")) {
		t.Error("a ROM was archived")
	}
}

// A restart can re-enter organize after the archive landed and staging went.
// That is a finished import, not a failure.
func TestOrganizeNZBCompletesFromExistingArchive(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	m := New(cfg, newTestJobs(t), nil)
	jobID := newJobID()
	m.Jobs().Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	storage := filepath.Join(t.TempDir(), "Recovered Game")
	dest := filepath.Join(cfg.GamesVaultPath, "Recovered Game.tar")
	writeFileT(t, dest, []byte("tar"))

	m.organizeNZBDownload(jobID, storage, "Recovered Game", "PC", "", true)

	job, _ := m.Jobs().Get(jobID)
	if status, _ := job["status"].(string); status != "completed" {
		t.Errorf("status = %q, want completed (job=%v)", status, job)
	}
	// An archive import is a copy on the recovery route too. Staging is gone
	// here, so the name is the only thing the mode can be derived from.
	if detail, _ := job["detail"].(string); detail != "Copied to GameVault" {
		t.Errorf("detail = %q, want %q", detail, "Copied to GameVault")
	}
	if !m.Jobs().LibraryHasSourceID("nzb:" + dest) {
		t.Error("existing archive was not tracked in the library")
	}
}

// The wanted set comes from the client's priorities at organize time, so a
// deselected pack is excluded whatever its name - including one that carries
// the client's partial suffix after a late deselection left real bytes in it.
// The torrent's display name is deliberately divergent from the on-disk root:
// a magnet's dn and the .torrent's internal folder name differ in the wild
// (measured live, where the divergence collapsed an MD5 subtree out of the
// set), so the root is derived from the file list, not from either name.
func TestOrganizeGameArchivesOnlyPriorityWantedFiles(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	jobs := newTestJobs(t)

	content := filepath.Join(t.TempDir(), "Filtered Game")
	writeFileT(t, filepath.Join(content, "setup.exe"), []byte("installer"))
	writeFileT(t, filepath.Join(content, "fg-01.bin"), []byte("payload"))
	writeFileT(t, filepath.Join(content, "MD5", "fitgirl-bins.md5"), []byte("hashes"))
	writeFileT(t, filepath.Join(content, "fg-02.bin.!qB"), []byte("leftover fragment"))

	qm := newQbitMock(t)
	qm.setFiles([]qbit.TorrentFile{
		{Name: "Filtered Game/setup.exe", Size: int64(len("installer")), Priority: 1},
		{Name: "Filtered Game/fg-01.bin", Size: int64(len("payload")), Priority: 1},
		{Name: "Filtered Game/MD5/fitgirl-bins.md5", Size: int64(len("hashes")), Priority: 1},
		{Name: "Filtered Game/fg-02.bin.!qB", Size: int64(len("leftover fragment")), Priority: 0},
	})
	m := New(cfg, jobs, qm.client())
	jobID := newJobID()
	jobs.Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	// Diverges from the file list's root folder on purpose.
	torrent := &qbit.Torrent{
		Name: "Filtered Game: Deluxe Edition (v1.0, MULTi10) [FitGirl Repack, Selective Download]",
		Hash: "pf1", ContentPath: content,
	}
	m.organizeGame(jobID, torrent, "PC", "", true, 1)

	got := tarEntries(t, filepath.Join(cfg.GamesVaultPath, "Filtered Game.tar"))
	if got["setup.exe"] != "installer" || got["fg-01.bin"] != "payload" {
		t.Errorf("archive contents = %v, want the wanted files", got)
	}
	if got["MD5/fitgirl-bins.md5"] != "hashes" {
		t.Error("the MD5 subtree was dropped from the wanted set")
	}
	if _, ok := got["fg-02.bin.!qB"]; ok {
		t.Error("the deselected fragment was archived despite priority 0")
	}

	// Under move the delete only fires after verify passed against the wanted
	// set - if the verify counted excluded files it would fail and degrade to
	// a keeping copy, so the delete call is the pin on that wiring.
	calls := qm.deleteCalls()
	if len(calls) != 1 || calls[0].hash != "pf1" || !calls[0].deleteFiles {
		t.Errorf("delete calls = %+v, want the torrent deleted with its files after a verified move", calls)
	}

	// The set is recorded in the sidecar for later occupancy and verify checks.
	sidecar, err := os.ReadFile(filepath.Join(cfg.GamesVaultPath, "Filtered Game.tar.gamarr.json"))
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	var meta map[string]any
	if err := json.Unmarshal(sidecar, &meta); err != nil {
		t.Fatalf("parse sidecar: %v", err)
	}
	if _, ok := meta["wanted_files"]; !ok {
		t.Error("sidecar does not record the wanted set")
	}
	if _, ok := meta["wanted_bytes"]; !ok {
		t.Error("sidecar does not record the wanted byte total")
	}
}

// The recorded set describes the archive only: a plain folder import writes no
// tar, so its sidecar must not carry wanted paths that point at nothing.
func TestFolderImportSidecarRecordsNoWantedSet(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = false
	jobs := newTestJobs(t)

	content := filepath.Join(t.TempDir(), "Plain Game")
	writeFileT(t, filepath.Join(content, "setup.exe"), []byte("installer"))

	qm := newQbitMock(t)
	qm.setFiles([]qbit.TorrentFile{
		{Name: "Plain Game/setup.exe", Size: int64(len("installer")), Priority: 1},
	})
	m := New(cfg, jobs, qm.client())
	jobID := newJobID()
	jobs.Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	torrent := &qbit.Torrent{Name: "Plain Game", Hash: "plain1", ContentPath: content}
	m.organizeGame(jobID, torrent, "PC", "", true, 1)

	waitJobStatus(t, jobs, jobID, "completed", minPollTimeout)
	sidecar, err := os.ReadFile(filepath.Join(cfg.GamesVaultPath, "Plain Game", ".gamarr.json"))
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	if strings.Contains(string(sidecar), "wanted_files") {
		t.Error("a folder import's sidecar recorded an archive's wanted set")
	}
}

// A file list with no common wrapper - flat bins beside an MD5/ folder - has
// an empty root, and whole names are then what the walk's relative paths are.
func TestWantedFilesWithNoCommonRootKeepsFullNames(t *testing.T) {
	cfg := newTestConfig(t)
	jobs := newTestJobs(t)

	qm := newQbitMock(t)
	qm.setFiles([]qbit.TorrentFile{
		{Name: "fg-01.bin", Priority: 1},
		{Name: "MD5/fitgirl-bins.md5", Priority: 1},
		{Name: "fg-02.bin.!qB", Priority: 0},
	})
	m := New(cfg, jobs, qm.client())

	got, known := m.wantedFiles(&qbit.Torrent{
		Name: "Some Long Display Name That Matches Nothing",
		Hash: "mixed-root", ContentPath: filepath.Join(cfg.QBSavePath, "whatever"),
	})

	if !known {
		t.Fatal("selection reported unknown, want it read from the file list")
	}
	if got == nil {
		t.Fatal("wanted set = nil, want the priority-1 names")
	}
	if _, ok := got["fg-01.bin"]; !ok {
		t.Error("the flat file is missing from the wanted set")
	}
	if _, ok := got["MD5/fitgirl-bins.md5"]; !ok {
		t.Error("the MD5 file lost its folder prefix in the wanted set")
	}
	if _, ok := got["fg-02.bin.!qB"]; ok {
		t.Error("the deselected file is in the wanted set")
	}
}

// An occupancy refusal is not the publish race: retrying an occupied
// destination lands on the same refusal, so the row must not carry the Retry
// hint that a race refusal would.
func TestOccupiedVaultRefusalCarriesNoRetryHint(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	jobs := newTestJobs(t)

	content := filepath.Join(t.TempDir(), "Filtered Game")
	writeFileT(t, filepath.Join(content, "setup.exe"), []byte("installer"))

	// A folder from the other layout: the import refuses rather than storing
	// the game a second time as an archive beside it.
	writeFileT(t, filepath.Join(cfg.GamesVaultPath, "Filtered Game", "setup.exe"), []byte("old"))

	qm := newQbitMock(t)
	qm.setFiles([]qbit.TorrentFile{
		{Name: "Filtered Game/setup.exe", Size: int64(len("installer")), Priority: 1},
	})
	m := New(cfg, jobs, qm.client())
	jobID := newJobID()
	jobs.Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	torrent := &qbit.Torrent{Name: "Filtered Game", Hash: "occ2", ContentPath: content}
	m.organizeGame(jobID, torrent, "PC", "", true, 1)

	job := waitJobStatus(t, jobs, jobID, "error", minPollTimeout)
	if errMsg, _ := job["error"].(string); !strings.Contains(errMsg, "already exists") {
		t.Errorf("error = %q, want the occupancy refusal", errMsg)
	}
	if detail, _ := job["detail"].(string); strings.Contains(detail, "use Retry") {
		t.Errorf("detail = %q, want no Retry hint on an occupancy refusal", detail)
	}
}

// A torrent whose file list will not read leaves the archive a guess: the
// placeholders qBittorrent leaves for deselected files are indistinguishable
// from real content without the priorities. VerifyArchive counts the same files
// the archive was written from, so it confirms that guess against itself and
// passes. Move must not rest on it - the download stays, which costs disk
// rather than content.
func TestArchiveImportKeepsTheDownloadWhenTheFileListWillNotRead(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	cfg.ImportMode = fileops.ModeMove

	content := filepath.Join(t.TempDir(), "Unread Game")
	writeFileT(t, filepath.Join(content, "setup.exe"), []byte("installer"))
	writeFileT(t, filepath.Join(content, "fg-02.bin.!qB"), []byte("deselected fragment"))

	qm := newQbitMock(t)
	// The torrent exists, but /torrents/files answers with nothing.
	qm.setFiles(nil)
	m := New(cfg, newTestJobs(t), qm.client())
	jobID := newJobID()
	m.Jobs().Set(jobID, map[string]interface{}{"status": "organizing", "error": nil})

	m.organizeGame(jobID, &qbit.Torrent{Name: "Unread Game", Hash: "ur1", ContentPath: content}, "PC", "", true, 1)

	if calls := qm.deleteCalls(); len(calls) != 0 {
		t.Fatalf("delete calls = %+v, want none: the archive was never confirmed", calls)
	}
	if _, err := os.Stat(filepath.Join(content, "setup.exe")); err != nil {
		t.Errorf("source should be left in place: %v", err)
	}
}

// An occupancy refusal has no Retry hint to write, but omitting the detail key
// leaves whatever the in-progress row last said. An error row that reads
// "Scans passed. Moving to library..." describes the opposite of what happened.
func TestOccupiedVaultRefusalReplacesTheInProgressDetail(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.VaultArchiveEnabled = true
	jobs := newTestJobs(t)

	content := filepath.Join(t.TempDir(), "Stale Detail Game")
	writeFileT(t, filepath.Join(content, "setup.exe"), []byte("installer"))
	writeFileT(t, filepath.Join(cfg.GamesVaultPath, "Stale Detail Game", "setup.exe"), []byte("old"))

	qm := newQbitMock(t)
	qm.setFiles([]qbit.TorrentFile{
		{Name: "Stale Detail Game/setup.exe", Size: int64(len("installer")), Priority: 1},
	})
	m := New(cfg, jobs, qm.client())
	jobID := newJobID()
	// The row organizeWithScan leaves behind just before the import runs.
	jobs.Set(jobID, map[string]interface{}{
		"status": "organizing", "detail": "Scans passed. Moving to library...", "error": nil,
	})

	m.organizeGame(jobID, &qbit.Torrent{Name: "Stale Detail Game", Hash: "sd1", ContentPath: content}, "PC", "", true, 1)

	job := waitJobStatus(t, jobs, jobID, "error", minPollTimeout)
	detail, _ := job["detail"].(string)
	if strings.Contains(detail, "Moving to library") {
		t.Errorf("detail = %q, want the refusal to replace the in-progress text", detail)
	}
	if strings.Contains(detail, "use Retry") {
		t.Errorf("detail = %q, want no Retry hint on an occupancy refusal", detail)
	}
	if detail == "" {
		t.Error("detail is empty, want the refusal explained")
	}
}
