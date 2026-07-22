//go:build !darwin && !linux

package patchset

import (
	"errors"
	"fmt"
	"io"
	"os"
	pathpkg "path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/nikbrik/coding_writer/internal/workspace"
)

type rootApplyDir struct {
	rel  string
	abs  string
	root *os.Root
	info os.FileInfo
}

type rootApplyFile struct {
	change               FileChange
	dir                  *rootApplyDir
	target, temp, backup string
}

type rootApplyTransaction struct {
	rootPath              string
	root                  *os.Root
	dirs                  map[string]*rootApplyDir
	files                 []rootApplyFile
	store                 Store
	allowExistingArtifact bool
	ownedArtifacts        map[string]bool
}

type rootNameInfo struct {
	exists  bool
	regular bool
	hash    string
	perm    os.FileMode
	data    []byte
}

func newWorkspaceApplyTransaction(root string, p PatchSet, store Store, createDirs, recovering bool) (workspaceApplyTransaction, error) {
	rootHandle, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	rootInfo, err := rootHandle.Stat(".")
	if err != nil {
		_ = rootHandle.Close()
		return nil, err
	}
	txn := &rootApplyTransaction{rootPath: root, root: rootHandle, dirs: map[string]*rootApplyDir{}, store: store, allowExistingArtifact: recovering, ownedArtifacts: map[string]bool{}}
	txn.dirs[""] = &rootApplyDir{rel: "", abs: root, root: rootHandle, info: rootInfo}
	for i, change := range p.Files {
		parent := pathpkg.Dir(change.Path)
		if parent == "." {
			parent = ""
		}
		dir, err := txn.openDir(parent, createDirs)
		if err != nil {
			_ = txn.Close()
			return nil, err
		}
		temp, backup := artifactNames(p.ID, i)
		txn.files = append(txn.files, rootApplyFile{change: change, dir: dir, target: pathpkg.Base(change.Path), temp: temp, backup: backup})
	}
	return txn, nil
}

func (t *rootApplyTransaction) openDir(rel string, create bool) (*rootApplyDir, error) {
	rel = strings.Trim(filepath.ToSlash(rel), "/")
	if dir, ok := t.dirs[rel]; ok {
		return dir, nil
	}
	if create {
		if err := t.root.MkdirAll(rel, 0o755); err != nil {
			return nil, err
		}
	}
	handle, err := t.root.OpenRoot(rel)
	if err != nil {
		return nil, err
	}
	info, err := handle.Stat(".")
	if err != nil {
		_ = handle.Close()
		return nil, err
	}
	dir := &rootApplyDir{rel: rel, abs: filepath.Join(t.rootPath, filepath.FromSlash(rel)), root: handle, info: info}
	t.dirs[rel] = dir
	return dir, nil
}

func (t *rootApplyTransaction) Close() error {
	var closeErr error
	for rel, dir := range t.dirs {
		if rel == "" {
			continue
		}
		closeErr = errors.Join(closeErr, dir.root.Close())
	}
	return errors.Join(closeErr, t.root.Close())
}

func (t *rootApplyTransaction) EnsureArtifacts(index int) error {
	f := &t.files[index]
	state, mode, err := t.targetState(f)
	if err != nil {
		return err
	}
	if f.change.Operation == "create" {
		if state == applyFileNew {
			return nil
		}
		if state != applyFileAbsent {
			return conflictErrorf("create target changed before install: %s", f.change.Path)
		}
		return t.ensureArtifact(f, f.temp, f.change.NewContent, f.change.NewSHA256, 0o644)
	}
	if state != applyFileBase && state != applyFileNew {
		return conflictErrorf("update target changed before install: %s", f.change.Path)
	}
	if err := t.ensureBackup(f, state); err != nil {
		return err
	}
	if state == applyFileNew {
		return nil
	}
	return t.ensureArtifact(f, f.temp, f.change.NewContent, f.change.NewSHA256, mode)
}

func (t *rootApplyTransaction) ensureBackup(f *rootApplyFile, state applyFileState) error {
	backup, err := t.nameInfo(f.dir, f.backup)
	if err != nil {
		return err
	}
	if backup.exists {
		if (!t.allowExistingArtifact && !t.ownsArtifact(f, f.backup)) || !backup.regular || backup.hash != f.change.BaseSHA256 {
			return conflictErrorf("invalid recovery backup for %s", f.change.Path)
		}
		if state == applyFileBase {
			target, targetErr := t.nameInfo(f.dir, f.target)
			if targetErr != nil || !target.regular || target.hash != f.change.BaseSHA256 {
				return conflictErrorf("file changed while refreshing backup mode: %s", f.change.Path)
			}
			return t.ensureArtifact(f, f.backup, string(backup.data), backup.hash, target.perm)
		}
		return nil
	}
	if state == applyFileNew {
		return errors.New("missing recovery backup for installed update")
	}
	target, err := t.nameInfo(f.dir, f.target)
	if err != nil || !target.regular || target.hash != f.change.BaseSHA256 {
		return conflictErrorf("file changed while creating backup: %s", f.change.Path)
	}
	if t.store.rename != nil {
		if err := t.store.rename(t.absName(f, f.target), t.absName(f, f.backup)); err != nil {
			return err
		}
		if err := t.ensureArtifact(f, f.target, string(target.data), target.hash, target.perm); err != nil {
			_ = t.store.rename(t.absName(f, f.backup), t.absName(f, f.target))
			return err
		}
		t.markArtifact(f, f.backup)
		return nil
	}
	return t.ensureArtifact(f, f.backup, string(target.data), target.hash, target.perm)
}

func (t *rootApplyTransaction) ensureArtifact(f *rootApplyFile, name, content, wantHash string, mode os.FileMode) error {
	info, err := t.nameInfo(f.dir, name)
	if err != nil {
		return err
	}
	if info.exists && ((!t.allowExistingArtifact && !t.ownsArtifact(f, name)) || !info.regular || info.hash != wantHash) {
		return conflictErrorf("transaction artifact changed for %s", f.change.Path)
	}
	flags := os.O_RDWR
	if !info.exists {
		flags |= os.O_CREATE | os.O_EXCL
	}
	file, err := f.dir.root.OpenFile(name, flags, mode.Perm())
	if err != nil {
		return err
	}
	if !info.exists {
		n, writeErr := file.Write([]byte(content))
		if writeErr != nil || n != len(content) {
			_ = file.Close()
			_ = f.dir.root.Remove(name)
			if writeErr != nil {
				return writeErr
			}
			return io.ErrShortWrite
		}
	}
	if err := file.Chmod(mode.Perm()); err != nil {
		_ = file.Close()
		return err
	}
	if t.store.syncFile != nil {
		err = t.store.syncFile(t.absName(f, name))
	} else {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		_ = f.dir.root.Remove(name)
		return errors.Join(err, closeErr)
	}
	t.markArtifact(f, name)
	return nil
}

func (t *rootApplyTransaction) artifactKey(f *rootApplyFile, name string) string {
	return f.dir.rel + "\x00" + name
}

func (t *rootApplyTransaction) ownsArtifact(f *rootApplyFile, name string) bool {
	return t.ownedArtifacts[t.artifactKey(f, name)]
}

func (t *rootApplyTransaction) markArtifact(f *rootApplyFile, name string) {
	t.ownedArtifacts[t.artifactKey(f, name)] = true
}

func (t *rootApplyTransaction) Install(index int) error {
	f := &t.files[index]
	state, _, err := t.targetState(f)
	if err != nil || state == applyFileNew {
		return err
	}
	artifact, err := t.nameInfo(f.dir, f.temp)
	if err != nil {
		return err
	}
	if !artifact.regular || artifact.hash != f.change.NewSHA256 {
		return conflictErrorf("transaction install artifact changed for %s", f.change.Path)
	}
	if f.change.Operation == "create" {
		if state != applyFileAbsent {
			return conflictErrorf("create target appeared before install: %s", f.change.Path)
		}
		if t.store.link != nil {
			err = t.store.link(t.absName(f, f.temp), t.absName(f, f.target))
		} else {
			err = f.dir.root.Link(f.temp, f.target)
		}
		if err == nil {
			err = f.dir.root.Remove(f.temp)
		}
		return err
	}
	if state != applyFileBase {
		return conflictErrorf("update target changed before install: %s", f.change.Path)
	}
	if t.store.rename != nil {
		return t.store.rename(t.absName(f, f.temp), t.absName(f, f.target))
	}
	return f.dir.root.Rename(f.temp, f.target)
}

func (t *rootApplyTransaction) Rollback(index int) error {
	f := &t.files[index]
	state, _, err := t.targetState(f)
	if err != nil {
		return err
	}
	if f.change.Operation == "create" {
		if state == applyFileNew {
			return f.dir.root.Remove(f.target)
		}
		return nil
	}
	backup, err := t.nameInfo(f.dir, f.backup)
	if err != nil {
		return err
	}
	if !backup.exists {
		if state == applyFileBase || state == applyFileOther || state == applyFileAbsent {
			return nil
		}
		return fmt.Errorf("missing recovery backup for %s", f.change.Path)
	}
	if !backup.regular || backup.hash != f.change.BaseSHA256 {
		return fmt.Errorf("invalid recovery backup for %s", f.change.Path)
	}
	if state == applyFileBase || state == applyFileOther {
		return nil
	}
	if t.store.rename != nil {
		if state != applyFileAbsent {
			_ = f.dir.root.Remove(f.target)
		}
		return t.store.rename(t.absName(f, f.backup), t.absName(f, f.target))
	}
	return f.dir.root.Rename(f.backup, f.target)
}

func (t *rootApplyTransaction) Cleanup(index int) error {
	f := &t.files[index]
	var cleanupErr error
	for _, artifact := range []struct{ name, hash string }{{f.temp, f.change.NewSHA256}, {f.backup, f.change.BaseSHA256}} {
		info, err := t.nameInfo(f.dir, artifact.name)
		if err != nil || !info.exists {
			cleanupErr = errors.Join(cleanupErr, err)
			continue
		}
		if !info.regular || info.hash != artifact.hash {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("refusing to remove changed transaction artifact"))
			continue
		}
		cleanupErr = errors.Join(cleanupErr, f.dir.root.Remove(artifact.name))
	}
	return cleanupErr
}

func (t *rootApplyTransaction) SyncFileDir(index int) error { return t.syncDir(t.files[index].dir) }

func (t *rootApplyTransaction) SyncAll() error {
	dirs := make([]*rootApplyDir, 0, len(t.dirs))
	for _, dir := range t.dirs {
		dirs = append(dirs, dir)
	}
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i].rel) > len(dirs[j].rel) })
	for _, dir := range dirs {
		if err := t.syncDir(dir); err != nil {
			return err
		}
	}
	return nil
}

func (t *rootApplyTransaction) syncDir(dir *rootApplyDir) error {
	if t.store.syncDir != nil {
		return t.store.syncDir(dir.abs)
	}
	f, err := dir.root.Open(".")
	if err != nil {
		return err
	}
	err = f.Sync()
	if errors.Is(err, os.ErrInvalid) {
		err = nil
	}
	return errors.Join(err, f.Close())
}

func (t *rootApplyTransaction) ValidateBindings() error {
	fresh, err := os.OpenRoot(t.rootPath)
	if err != nil {
		return err
	}
	defer fresh.Close()
	for rel, held := range t.dirs {
		current, err := fresh.Stat(relOrDot(rel))
		if err != nil || !os.SameFile(current, held.info) {
			return fmt.Errorf("workspace directory binding changed: %s", rel)
		}
	}
	return nil
}

func (t *rootApplyTransaction) VerifyAllNew() error {
	for i := range t.files {
		state, _, err := t.targetState(&t.files[i])
		if err != nil || state != applyFileNew {
			return conflictErrorf("installed file does not match reviewed content: %s", t.files[i].change.Path)
		}
	}
	return nil
}

func (t *rootApplyTransaction) targetState(f *rootApplyFile) (applyFileState, os.FileMode, error) {
	info, err := t.nameInfo(f.dir, f.target)
	if err != nil {
		return applyFileOther, 0, err
	}
	if !info.exists {
		return applyFileAbsent, 0, nil
	}
	if !info.regular {
		return applyFileOther, 0, nil
	}
	if info.hash == f.change.NewSHA256 {
		return applyFileNew, info.perm, nil
	}
	if info.hash == f.change.BaseSHA256 {
		return applyFileBase, info.perm, nil
	}
	return applyFileOther, info.perm, nil
}

func (t *rootApplyTransaction) nameInfo(dir *rootApplyDir, name string) (rootNameInfo, error) {
	info, err := dir.root.Lstat(name)
	if err != nil {
		if os.IsNotExist(err) {
			return rootNameInfo{}, nil
		}
		return rootNameInfo{}, err
	}
	if !info.Mode().IsRegular() {
		return rootNameInfo{exists: true}, nil
	}
	f, err := dir.root.Open(name)
	if err != nil {
		return rootNameInfo{}, err
	}
	data, readErr := io.ReadAll(io.LimitReader(f, workspace.MaxPatchBytes+1))
	closeErr := f.Close()
	if readErr != nil || closeErr != nil {
		return rootNameInfo{}, errors.Join(readErr, closeErr)
	}
	if len(data) > workspace.MaxPatchBytes {
		return rootNameInfo{}, errors.New("workspace transaction file exceeds size limit")
	}
	return rootNameInfo{exists: true, regular: true, hash: workspace.Hash(data), perm: info.Mode().Perm(), data: data}, nil
}

func (t *rootApplyTransaction) absName(f *rootApplyFile, name string) string {
	return filepath.Join(f.dir.abs, name)
}

func relOrDot(rel string) string {
	if rel == "" {
		return "."
	}
	return rel
}
