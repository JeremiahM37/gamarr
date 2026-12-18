package download

import (
	"archive/zip"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

var allExtensions = extractOptions{extensions: extractableExtensions}

// stubExtractor replaces the 7z/unrar call for one test. Each archive yields
// one file named after it, so a test can tell which archives were opened.
func stubExtractor(t *testing.T, fn func(archive, out string) error) *[]string {
	t.Helper()
	var opened []string
	prev := runExtractor
	runExtractor = func(archive, out string) error {
		opened = append(opened, filepath.Base(archive))
		if fn != nil {
			return fn(archive, out)
		}
		return os.WriteFile(filepath.Join(out, "inside.bin"), []byte(filepath.Base(archive)), 0644)
	}
	t.Cleanup(func() { runExtractor = prev })
	return &opened
}

// partials lists the in-progress folders left in dir.
func partials(t *testing.T, dir string) []string {
	t.Helper()
	var found []string
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(d.Name(), extractPartialSuffix) {
			found = append(found, path)
		}
		return nil
	})
	return found
}

// Issue #75: extraction ran on the whole platform folder, so it opened
// archives that other jobs and other tools had put there.
func TestExtractionOpensOnlyTheJobsOwnArchive(t *testing.T) {
	opened := stubExtractor(t, nil)
	platform := t.TempDir()
	dest := filepath.Join(platform, "Game (USA).zip")
	writeFileT(t, dest, []byte("zip"))
	writeFileT(t, filepath.Join(platform, "Someone Else (USA).zip"), []byte("zip"))
	writeFileT(t, filepath.Join(platform, "Other Tool", "Their Game.7z"), []byte("7z"))

	got, n := extractJobArchives(dest, allExtensions)

	if n != 1 || strings.Join(*opened, ",") != "Game (USA).zip" {
		t.Fatalf("opened %v (%d extracted), want only the job's archive", *opened, n)
	}
	if got != dest {
		t.Errorf("result = %q, want the archive, which is kept by default", got)
	}
	if !pathExists(filepath.Join(platform, "Game (USA).zip.extracted", "inside.bin")) {
		t.Error("the job's archive was not extracted")
	}
	if pathExists(filepath.Join(platform, "Someone Else (USA).zip.extracted")) {
		t.Error("an archive the job did not import was extracted")
	}
}

func TestExtractionOfAnImportedFolderStaysInsideIt(t *testing.T) {
	opened := stubExtractor(t, nil)
	platform := t.TempDir()
	dest := filepath.Join(platform, "Collection")
	writeFileT(t, filepath.Join(dest, "a.zip"), []byte("zip"))
	writeFileT(t, filepath.Join(dest, "disc", "b.7z"), []byte("7z"))
	writeFileT(t, filepath.Join(dest, "c.sfc"), []byte("rom"))
	writeFileT(t, filepath.Join(dest, "done.zip"), []byte("zip"))
	if err := os.MkdirAll(filepath.Join(dest, "done.zip.extracted"), 0755); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, filepath.Join(platform, "loose.zip"), []byte("zip"))

	got, n := extractJobArchives(dest, allExtensions)

	if got != dest || n != 2 {
		t.Fatalf("got %q, %d extracted; want the folder and 2", got, n)
	}
	want := map[string]bool{"a.zip": true, "b.7z": true}
	for _, name := range *opened {
		if !want[name] {
			t.Errorf("opened %s", name)
		}
	}
	if pathExists(filepath.Join(platform, "loose.zip.extracted")) {
		t.Error("an archive beside the imported folder was extracted")
	}
}

func TestExtractionHonorsTheExtensionList(t *testing.T) {
	opened := stubExtractor(t, nil)
	platform := t.TempDir()
	zipped := filepath.Join(platform, "Game.ZIP")
	sevenZip := filepath.Join(platform, "Game.7Z")
	writeFileT(t, zipped, []byte("zip"))
	writeFileT(t, sevenZip, []byte("7z"))
	opts := extractOptions{extensions: []string{".7z", ".rar"}}

	extractJobArchives(zipped, opts)
	extractJobArchives(sevenZip, opts)

	if strings.Join(*opened, ",") != "Game.7Z" {
		t.Errorf("opened %v, want only the .7z: .zip is not on the list", *opened)
	}
}

func TestExtractOptionsFromConfig(t *testing.T) {
	m := New(newTestConfig(t), newTestJobs(t), nil)
	if got := m.extractOptions().extensions; strings.Join(got, ",") != ".zip,.7z,.rar" {
		t.Errorf("unset list = %v, want every type the extractors open", got)
	}
	m.cfg.ExtractExtensions = []string{".7z", ".tar", ".RAR"}
	m.cfg.ExtractDeleteArchive = true
	opts := m.extractOptions()
	if strings.Join(opts.extensions, ",") != ".7z,.rar" {
		t.Errorf("extensions = %v, want .7z,.rar (.tar cannot be extracted)", opts.extensions)
	}
	if !opts.deleteArchive {
		t.Error("deleteArchive not carried over")
	}
}

// A scanner must never see a folder that is still being written: the contents
// go to a hidden partial beside the archive and appear under their real name
// only once complete.
func TestExtractionIsPublishedOnlyWhenComplete(t *testing.T) {
	platform := t.TempDir()
	archive := filepath.Join(platform, "Game.7z")
	writeFileT(t, archive, []byte("7z"))
	stubExtractor(t, func(_, out string) error {
		name := filepath.Base(out)
		if filepath.Dir(out) != platform || !strings.HasPrefix(name, ".") || !strings.HasSuffix(name, extractPartialSuffix) {
			t.Errorf("extracting into %q, want a hidden partial beside the archive", out)
		}
		if pathExists(archive + extractedSuffix) {
			t.Error("the result is visible before the extraction finished")
		}
		return os.WriteFile(filepath.Join(out, "game.iso"), []byte("iso"), 0644)
	})

	extractJobArchives(archive, allExtensions)

	if !pathExists(filepath.Join(archive+extractedSuffix, "game.iso")) {
		t.Fatal("result missing")
	}
	info, err := os.Stat(archive + extractedSuffix)
	if err != nil || info.Mode().Perm() != 0755 {
		t.Errorf("result folder mode = %v, %v; want 0755", info.Mode(), err)
	}
	if left := partials(t, platform); len(left) != 0 {
		t.Errorf("partials left behind: %v", left)
	}
}

func TestFailedExtractionLeavesNothing(t *testing.T) {
	platform := t.TempDir()
	archive := filepath.Join(platform, "Broken.zip")
	writeFileT(t, archive, []byte("not a zip"))
	stubExtractor(t, func(_, out string) error {
		os.WriteFile(filepath.Join(out, "half.bin"), []byte("half"), 0644)
		return errors.New("CRC failed")
	})

	got, n := extractJobArchives(archive, extractOptions{extensions: extractableExtensions, deleteArchive: true})

	if n != 0 || got != archive {
		t.Errorf("got %q, %d; want the archive untouched", got, n)
	}
	if !pathExists(archive) {
		t.Error("a failed extraction deleted the archive")
	}
	if pathExists(archive+extractedSuffix) || pathExists(filepath.Join(platform, "Broken")) {
		t.Error("a failed extraction published a result")
	}
	if left := partials(t, platform); len(left) != 0 {
		t.Errorf("partials left behind: %v", left)
	}
}

func TestExtractionCanReplaceTheArchive(t *testing.T) {
	stubExtractor(t, nil)
	opts := extractOptions{extensions: extractableExtensions, deleteArchive: true}

	t.Run("contents take the archive's name", func(t *testing.T) {
		platform := t.TempDir()
		archive := filepath.Join(platform, "Game (USA).7z")
		writeFileT(t, archive, []byte("7z"))

		got, n := extractJobArchives(archive, opts)

		want := filepath.Join(platform, "Game (USA)")
		if n != 1 || got != want {
			t.Fatalf("got %q, %d; want %q", got, n, want)
		}
		if pathExists(archive) {
			t.Error("archive kept")
		}
		if !pathExists(filepath.Join(want, "inside.bin")) {
			t.Error("contents missing")
		}
	})

	t.Run("a taken name falls back to .extracted", func(t *testing.T) {
		platform := t.TempDir()
		archive := filepath.Join(platform, "Game (USA).7z")
		writeFileT(t, archive, []byte("7z"))
		writeFileT(t, filepath.Join(platform, "Game (USA)", "theirs.bin"), []byte("x"))

		got, _ := extractJobArchives(archive, opts)

		if got != archive+extractedSuffix {
			t.Errorf("got %q, want %q", got, archive+extractedSuffix)
		}
		if !pathExists(filepath.Join(platform, "Game (USA)", "theirs.bin")) {
			t.Error("an existing folder was disturbed")
		}
	})

	t.Run("archives inside a folder are replaced in place", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "Collection")
		writeFileT(t, filepath.Join(dest, "a.zip"), []byte("zip"))

		got, n := extractJobArchives(dest, opts)

		if got != dest || n != 1 {
			t.Fatalf("got %q, %d; want the folder", got, n)
		}
		if pathExists(filepath.Join(dest, "a.zip")) || !pathExists(filepath.Join(dest, "a", "inside.bin")) {
			t.Error("a.zip was not replaced by its contents")
		}
	})
}

func TestMultiPartRARIsOpenedOnceAndRemovedWhole(t *testing.T) {
	opened := stubExtractor(t, nil)
	platform := t.TempDir()
	for _, name := range []string{"Game.part1.rar", "Game.part2.rar", "Game.part03.rar", "Other.part2.rar"} {
		writeFileT(t, filepath.Join(platform, name), []byte("rar"))
	}
	dest := filepath.Join(platform, "Game.part1.rar")

	got, n := extractJobArchives(dest, extractOptions{extensions: extractableExtensions, deleteArchive: true})

	if n != 1 || strings.Join(*opened, ",") != "Game.part1.rar" {
		t.Fatalf("opened %v, want the first volume only", *opened)
	}
	if got != filepath.Join(platform, "Game") {
		t.Errorf("result = %q", got)
	}
	for _, name := range []string{"Game.part1.rar", "Game.part2.rar", "Game.part03.rar"} {
		if pathExists(filepath.Join(platform, name)) {
			t.Errorf("%s kept after its set was extracted", name)
		}
	}
	if !pathExists(filepath.Join(platform, "Other.part2.rar")) {
		t.Error("a volume of another set was removed")
	}

	// A later volume handed over on its own is not opened.
	later := filepath.Join(t.TempDir(), "Solo.part2.rar")
	writeFileT(t, later, []byte("rar"))
	if _, n := extractJobArchives(later, allExtensions); n != 0 {
		t.Error("a later volume was opened on its own")
	}
}

func TestExtractionDropsLinks(t *testing.T) {
	platform := t.TempDir()
	archive := filepath.Join(platform, "Game.zip")
	writeFileT(t, archive, []byte("zip"))
	stubExtractor(t, func(_, out string) error {
		os.WriteFile(filepath.Join(out, "game.iso"), []byte("iso"), 0644)
		os.MkdirAll(filepath.Join(out, "disc"), 0755)
		os.WriteFile(filepath.Join(out, "disc", "track.bin"), []byte("bin"), 0644)
		os.Symlink("/etc/passwd", filepath.Join(out, "passwd"))
		os.Symlink("/", filepath.Join(out, "disc", "root"))
		return nil
	})

	extractJobArchives(archive, allExtensions)

	result := archive + extractedSuffix
	for _, kept := range []string{"game.iso", filepath.Join("disc", "track.bin")} {
		if !pathExists(filepath.Join(result, kept)) {
			t.Errorf("%s missing", kept)
		}
	}
	for _, link := range []string{"passwd", filepath.Join("disc", "root")} {
		if _, err := os.Lstat(filepath.Join(result, link)); !os.IsNotExist(err) {
			t.Errorf("link %s published (err %v)", link, err)
		}
	}
}

// A symlink import leaves the client's own folder behind the link; extraction
// must not write into it.
func TestExtractionDoesNotWriteIntoALinkedFolder(t *testing.T) {
	opened := stubExtractor(t, nil)
	client := t.TempDir()
	writeFileT(t, filepath.Join(client, "Seeding", "a.zip"), []byte("zip"))
	dest := filepath.Join(t.TempDir(), "Seeding")
	if err := os.Symlink(filepath.Join(client, "Seeding"), dest); err != nil {
		t.Fatal(err)
	}

	extractJobArchives(dest, allExtensions)

	if len(*opened) != 0 || pathExists(filepath.Join(client, "Seeding", "a.zip.extracted")) {
		t.Errorf("extracted into the client's folder: opened %v", *opened)
	}
}

func TestExtractionWithRealArchive(t *testing.T) {
	if _, err := exec.LookPath("7z"); err != nil {
		t.Skip("7z not installed")
	}
	platform := t.TempDir()
	archive := filepath.Join(platform, "Game.zip")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("game.iso")
	w.Write([]byte("iso"))
	link := &zip.FileHeader{Name: "passwd", Method: zip.Store}
	link.SetMode(os.ModeSymlink | 0777)
	w, _ = zw.CreateHeader(link)
	w.Write([]byte("/etc/passwd"))
	zw.Close()
	f.Close()

	got, n := extractJobArchives(archive, extractOptions{extensions: extractableExtensions, deleteArchive: true})

	if n != 1 || got != filepath.Join(platform, "Game") {
		t.Fatalf("got %q, %d", got, n)
	}
	if data, err := os.ReadFile(filepath.Join(got, "game.iso")); err != nil || string(data) != "iso" {
		t.Errorf("game.iso = %q, %v", data, err)
	}
	if _, err := os.Lstat(filepath.Join(got, "passwd")); !os.IsNotExist(err) {
		t.Errorf("the archive's symlink was published (err %v)", err)
	}
	if pathExists(archive) {
		t.Error("archive kept")
	}
}

func TestMaybeExtractArchives(t *testing.T) {
	t.Run("disabled is a no-op", func(t *testing.T) {
		opened := stubExtractor(t, nil)
		m := New(newTestConfig(t), newTestJobs(t), nil)
		dest := filepath.Join(t.TempDir(), "a.zip")
		writeFileT(t, dest, []byte("zip"))
		if got := m.maybeExtractArchives("nojob", dest); got != dest || len(*opened) != 0 {
			t.Errorf("got %q, opened %v", got, *opened)
		}
	})

	t.Run("enabled notes the extraction on the job", func(t *testing.T) {
		stubExtractor(t, nil)
		jobs := newTestJobs(t)
		m := New(newTestConfig(t), jobs, nil)
		m.SaveSettings(&Settings{ExtractArchives: true})
		jobID := newJobID()
		jobs.Set(jobID, map[string]interface{}{"status": "completed", "detail": "Moved"})
		dest := filepath.Join(t.TempDir(), "a.zip")
		writeFileT(t, dest, []byte("zip"))

		m.maybeExtractArchives(jobID, dest)

		job, _ := jobs.Get(jobID)
		if detail, _ := job["detail"].(string); detail != "Moved (extracted 1 archive(s))" {
			t.Errorf("detail = %q", detail)
		}
	})

	t.Run("missing dest is left alone", func(t *testing.T) {
		m := New(newTestConfig(t), newTestJobs(t), nil)
		m.SaveSettings(&Settings{ExtractArchives: true})
		ghost := filepath.Join(t.TempDir(), "ghost")
		if got := m.maybeExtractArchives("nojob", ghost); got != ghost {
			t.Errorf("got %q", got)
		}
	})
}

// The library entry and its sidecar are written after extraction, so with the
// archive deleted they name the folder that holds the game, not a missing file.
func TestImportRecordsTheExtractedFolder(t *testing.T) {
	stubExtractor(t, nil)
	m, jobID, src := ddlFixture(t, "Game (USA).zip", nil)
	m.cfg.ExtractDeleteArchive = true
	m.SaveSettings(&Settings{ExtractArchives: true})

	m.organizeDDLFile(jobID, src, "Game", "SNES", "snes", false)

	folder := filepath.Join(m.cfg.GamesRomsPath, "snes", "Game (USA)")
	if !pathExists(filepath.Join(folder, "inside.bin")) {
		t.Fatal("contents not in the library")
	}
	if pathExists(filepath.Join(m.cfg.GamesRomsPath, "snes", "Game (USA).zip")) {
		t.Error("archive kept")
	}
	if !pathExists(filepath.Join(folder, ".gamarr.json")) {
		t.Error("sidecar not written for the extracted folder")
	}
	page := m.jobs.GetLibraryPage(1, 10, "", "")
	if len(page.Items) != 1 || page.Items[0].FilePath != folder {
		t.Fatalf("library = %+v, want one entry at %s", page.Items, folder)
	}
}
