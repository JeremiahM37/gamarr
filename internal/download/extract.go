package download

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// extractedSuffix names the folder an archive's contents go to while the
// archive itself stays in the library.
const extractedSuffix = ".extracted"

// extractPartialSuffix marks an extraction still in progress. With the leading
// dot it shares the vault archive's convention: Gamarr's own scan and library
// scanners skip it, so a half-extracted folder is never picked up.
const extractPartialSuffix = ".partial"

// extractableExtensions are the archive types the extractors can open.
// EXTRACT_EXTENSIONS narrows this list; it cannot add to it.
var extractableExtensions = []string{".zip", ".7z", ".rar"}

// rarVolumeRe matches one volume of a multi-part RAR set ("Game.part02.rar").
// Only the first volume is opened: the extractor reads the rest of the set
// from it, and opening a later volume on its own just fails.
var rarVolumeRe = regexp.MustCompile(`(?i)^(.*)\.part0*([0-9]+)\.rar$`)

var errAlreadyExtracted = errors.New("already extracted")

// runExtractor unpacks archive into the empty directory out. It is a variable
// so tests can observe an extraction while it runs.
var runExtractor = func(archive, out string) error {
	var cmd *exec.Cmd
	if strings.EqualFold(filepath.Ext(archive), ".rar") {
		if _, err := exec.LookPath("unrar"); err == nil {
			cmd = exec.Command("unrar", "x", "-o+", "-y", archive, out+string(filepath.Separator))
		}
	}
	if cmd == nil {
		// The image ships 7z only, so RAR falls back to it when unrar is absent.
		cmd = exec.Command("7z", "x", "-o"+out, "-y", archive)
	}
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %w: %s", filepath.Base(cmd.Path), err, lastLine(output))
	}
	return nil
}

func lastLine(output []byte) string {
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	return sanitizeLog(strings.TrimSpace(lines[len(lines)-1]))
}

type extractOptions struct {
	extensions    []string
	deleteArchive bool
}

func (m *Manager) extractOptions() extractOptions {
	opts := extractOptions{deleteArchive: m.cfg.ExtractDeleteArchive}
	for _, ext := range m.cfg.ExtractExtensions {
		ext = strings.ToLower(ext)
		if slices.Contains(extractableExtensions, ext) {
			opts.extensions = append(opts.extensions, ext)
		} else {
			slog.Warn("EXTRACT_EXTENSIONS names a type Gamarr cannot extract; ignoring it", "extension", sanitizeLog(ext))
		}
	}
	if len(m.cfg.ExtractExtensions) == 0 {
		opts.extensions = extractableExtensions
	}
	return opts
}

// maybeExtractArchives extracts the archives one job imported, when extraction
// is on, and returns the path that now holds the import. That is dest unless
// dest was a single archive that has been replaced by its contents, so the
// caller records the library entry and sidecar against what is really there.
func (m *Manager) maybeExtractArchives(jobID, dest string) string {
	settings := m.LoadSettings()
	if !settings.ExtractArchives {
		return dest
	}
	result, extracted := extractJobArchives(dest, m.extractOptions())
	if extracted > 0 {
		job, ok := m.jobs.Get(jobID)
		if ok {
			detail, _ := job["detail"].(string)
			m.jobs.Update(jobID, "detail", fmt.Sprintf("%s (extracted %d archive(s))", detail, extracted))
		}
		slog.Info("extracted archives", "count", extracted)
	}
	return result
}

// extractJobArchives extracts the archives that belong to one import: dest
// itself when the job imported an archive, or the archives inside the folder
// the job imported. Nothing else in the platform folder is touched, since
// other jobs and other tools keep their files there too. It returns the path
// that now holds the import and how many archives it extracted.
func extractJobArchives(dest string, opts extractOptions) (string, int) {
	archives, single := jobArchives(dest, opts.extensions)
	result, extracted := dest, 0
	for _, archive := range archives {
		target, err := extractArchive(archive, opts.deleteArchive)
		if errors.Is(err, errAlreadyExtracted) {
			continue
		}
		if err != nil {
			slog.Warn("extraction failed", "archive", sanitizeLog(filepath.Base(archive)), "error", err)
			continue
		}
		extracted++
		slog.Info("extracted archive", "name", sanitizeLog(filepath.Base(archive)), "to", sanitizeLog(filepath.Base(target)))
		if single && !pathExists(dest) {
			result = target
		}
	}
	return result, extracted
}

// jobArchives lists the archives under dest that extraction applies to, and
// whether dest is itself the one archive.
func jobArchives(dest string, extensions []string) ([]string, bool) {
	info, err := os.Lstat(dest)
	if err != nil {
		return nil, false
	}
	if info.Mode()&os.ModeSymlink != 0 {
		// A symlink import points into the download client's folder. A linked
		// archive can be read through the link, with the contents written
		// beside the link; a linked folder is the client's own, and is not
		// written into.
		target, err := os.Stat(dest)
		if err != nil || target.IsDir() {
			return nil, false
		}
		info = target
	}
	if !info.IsDir() {
		if extractable(dest, extensions) {
			return []string{dest}, true
		}
		return nil, false
	}
	var archives []string
	filepath.WalkDir(dest, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == dest {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			// Hidden folders are work in progress, and a finished result is
			// not opened again.
			if strings.HasPrefix(name, ".") || strings.HasSuffix(name, extractedSuffix) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasPrefix(name, ".") && extractable(path, extensions) {
			archives = append(archives, path)
		}
		return nil
	})
	return archives, false
}

func extractable(path string, extensions []string) bool {
	if !slices.Contains(extensions, strings.ToLower(filepath.Ext(path))) {
		return false
	}
	if m := rarVolumeRe.FindStringSubmatch(filepath.Base(path)); m != nil {
		n, _ := strconv.Atoi(m[2])
		return n == 1
	}
	return true
}

// extractArchive unpacks one archive beside itself. The contents go to a
// hidden partial folder first and are renamed into place only once complete
// and stripped of links, so a scanner never sees a half-extracted folder and a
// failed extraction leaves nothing behind. It returns where the contents are.
func extractArchive(archive string, deleteArchive bool) (string, error) {
	if pathExists(archive + extractedSuffix) {
		return "", errAlreadyExtracted
	}
	tmp, err := os.MkdirTemp(filepath.Dir(archive), "."+filepath.Base(archive)+".*"+extractPartialSuffix)
	if err != nil {
		return "", err
	}
	published := false
	defer func() {
		if !published {
			os.RemoveAll(tmp)
		}
	}()

	if err := runExtractor(archive, tmp); err != nil {
		return "", err
	}
	dropped, err := dropLinks(tmp)
	if err != nil {
		return "", err
	}
	if dropped > 0 {
		slog.Warn("dropped links from extracted archive", "archive", sanitizeLog(filepath.Base(archive)), "count", dropped)
	}
	// MkdirTemp creates the folder 0700; the result is an ordinary folder.
	if err := os.Chmod(tmp, 0755); err != nil {
		return "", err
	}

	target := archive + extractedSuffix
	if deleteArchive {
		// With the archive gone, the contents take its name: "Game (USA).7z"
		// becomes the folder "Game (USA)", not "Game (USA).7z.extracted".
		if bare := archiveBaseName(archive); bare != "" && !pathExists(bare) {
			target = bare
		}
	}
	if err := os.Rename(tmp, target); err != nil {
		return "", err
	}
	published = true

	if deleteArchive {
		for _, volume := range archiveVolumes(archive) {
			if err := os.Remove(volume); err != nil {
				slog.Warn("could not remove extracted archive", "archive", sanitizeLog(filepath.Base(volume)), "error", err)
			}
		}
	}
	return target, nil
}

// archiveBaseName is the archive's path without its extension, or without the
// ".partN.rar" of a multi-part set. It is empty when nothing is left.
func archiveBaseName(archive string) string {
	name := filepath.Base(archive)
	if m := rarVolumeRe.FindStringSubmatch(name); m != nil {
		name = m[1]
	} else {
		name = strings.TrimSuffix(name, filepath.Ext(name))
	}
	name = strings.TrimSpace(name)
	if name == "" || strings.HasPrefix(name, ".") {
		return ""
	}
	return filepath.Join(filepath.Dir(archive), name)
}

// archiveVolumes lists the files that make up an archive: the archive itself,
// or every volume of a multi-part RAR set.
func archiveVolumes(archive string) []string {
	m := rarVolumeRe.FindStringSubmatch(filepath.Base(archive))
	if m == nil {
		return []string{archive}
	}
	entries, err := os.ReadDir(filepath.Dir(archive))
	if err != nil {
		return []string{archive}
	}
	var volumes []string
	for _, e := range entries {
		if v := rarVolumeRe.FindStringSubmatch(e.Name()); v != nil && v[1] == m[1] && !e.IsDir() {
			volumes = append(volumes, filepath.Join(filepath.Dir(archive), e.Name()))
		}
	}
	return volumes
}

// dropLinks removes everything under root that is not a regular file or a
// folder. A symlink in a downloaded archive can point anywhere on the host,
// and a library has no use for devices or pipes either.
func dropLinks(root string) (int, error) {
	dropped := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root || d.IsDir() {
			return nil
		}
		if d.Type().IsRegular() {
			return nil
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		dropped++
		return nil
	})
	return dropped, err
}
