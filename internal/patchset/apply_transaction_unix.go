//go:build darwin || linux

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
	"golang.org/x/sys/unix"
)

type unixFileIdentity struct {
	dev uint64
	ino uint64
}

type unixApplyDir struct {
	rel      string
	abs      string
	fd       int
	identity unixFileIdentity
}

type unixApplyFile struct {
	change               FileChange
	dir                  *unixApplyDir
	target, temp, backup string
	installIdentity      unixFileIdentity
	installPerm          os.FileMode
	installReady         bool
}

type unixApplyTransaction struct {
	rootPath              string
	root                  *unixApplyDir
	dirs                  map[string]*unixApplyDir
	files                 []unixApplyFile
	store                 Store
	allowExistingArtifact bool
	ownedArtifacts        map[string]bool
}

type unixNameInfo struct {
	exists   bool
	regular  bool
	hash     string
	perm     os.FileMode
	data     []byte
	nlink    uint64
	identity unixFileIdentity
}

func newWorkspaceApplyTransaction(root string, p PatchSet, store Store, createDirs, recovering bool) (workspaceApplyTransaction, error) {
	rootFD, err := unixOpenAbsoluteDir(root)
	if err != nil {
		return nil, fmt.Errorf("open workspace root without symlinks: %w", err)
	}
	identity, err := unixFDIdentity(rootFD)
	if err != nil {
		_ = unix.Close(rootFD)
		return nil, err
	}
	txn := &unixApplyTransaction{
		rootPath:              root,
		root:                  &unixApplyDir{rel: "", abs: root, fd: rootFD, identity: identity},
		dirs:                  map[string]*unixApplyDir{},
		store:                 store,
		allowExistingArtifact: recovering,
		ownedArtifacts:        map[string]bool{},
	}
	txn.dirs[""] = txn.root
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
		target := pathpkg.Base(change.Path)
		if target == temp || target == backup {
			_ = txn.Close()
			return nil, errors.New("patch target collides with transaction artifact")
		}
		txn.files = append(txn.files, unixApplyFile{change: change, dir: dir, target: target, temp: temp, backup: backup})
	}
	return txn, nil
}

func (t *unixApplyTransaction) Close() error {
	dirs := make([]*unixApplyDir, 0, len(t.dirs))
	for _, dir := range t.dirs {
		dirs = append(dirs, dir)
	}
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i].rel) > len(dirs[j].rel) })
	var closeErr error
	for _, dir := range dirs {
		if dir.fd >= 0 {
			if err := unix.Close(dir.fd); err != nil {
				closeErr = errors.Join(closeErr, err)
			}
			dir.fd = -1
		}
	}
	return closeErr
}

func (t *unixApplyTransaction) openDir(rel string, create bool) (*unixApplyDir, error) {
	rel = strings.Trim(filepath.ToSlash(rel), "/")
	if dir, ok := t.dirs[rel]; ok {
		return dir, nil
	}
	current := t.root
	key := ""
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return nil, errors.New("unsafe transaction directory")
		}
		if key == "" {
			key = part
		} else {
			key += "/" + part
		}
		if cached, ok := t.dirs[key]; ok {
			current = cached
			continue
		}
		fd, err := unix.Openat(current.fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if errors.Is(err, unix.ENOENT) && create {
			if mkdirErr := unix.Mkdirat(current.fd, part, 0o755); mkdirErr != nil && !errors.Is(mkdirErr, unix.EEXIST) {
				return nil, fmt.Errorf("create workspace directory %s: %w", key, mkdirErr)
			}
			fd, err = unix.Openat(current.fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		}
		if err != nil {
			return nil, conflictErrorf("open workspace directory %s without symlinks: %v", key, err)
		}
		identity, err := unixFDIdentity(fd)
		if err != nil {
			_ = unix.Close(fd)
			return nil, err
		}
		current = &unixApplyDir{rel: key, abs: filepath.Join(t.rootPath, filepath.FromSlash(key)), fd: fd, identity: identity}
		t.dirs[key] = current
	}
	return current, nil
}

func (t *unixApplyTransaction) EnsureArtifacts(index int) error {
	file := &t.files[index]
	state, mode, err := t.targetState(file)
	if err != nil {
		return err
	}
	switch file.change.Operation {
	case "create":
		switch state {
		case applyFileAbsent:
			if err := t.ensureArtifact(file, file.temp, file.change.NewContent, file.change.NewSHA256, 0o644); err != nil {
				return err
			}
			return t.captureInstallArtifact(file, 0o644)
		case applyFileNew:
			return t.captureRecoveredTarget(file, 0o644)
		default:
			return conflictErrorf("create target changed before install: %s", file.change.Path)
		}
	case "update":
		if state != applyFileBase && state != applyFileNew {
			return conflictErrorf("update target changed before install: %s", file.change.Path)
		}
		if err := t.ensureBackup(file, state); err != nil {
			return err
		}
		if state == applyFileNew {
			backup, err := t.nameInfo(file.dir, file.backup, workspace.MaxPatchBytes)
			if err != nil {
				return err
			}
			return t.captureRecoveredTarget(file, backup.perm)
		}
		if err := t.ensureArtifact(file, file.temp, file.change.NewContent, file.change.NewSHA256, mode); err != nil {
			return err
		}
		return t.captureInstallArtifact(file, mode)
	default:
		return errors.New("unsupported patch operation")
	}
}

func (t *unixApplyTransaction) captureInstallArtifact(file *unixApplyFile, expectedMode os.FileMode) error {
	artifact, err := t.nameInfo(file.dir, file.temp, workspace.MaxPatchBytes)
	if err != nil {
		return err
	}
	if !artifact.regular || artifact.hash != file.change.NewSHA256 || artifact.nlink != 1 || artifact.perm != expectedMode.Perm() {
		return conflictErrorf("transaction install artifact changed for %s", file.change.Path)
	}
	file.installIdentity = artifact.identity
	file.installPerm = expectedMode.Perm()
	file.installReady = true
	return nil
}

func (t *unixApplyTransaction) captureRecoveredTarget(file *unixApplyFile, expectedMode os.FileMode) error {
	target, err := t.nameInfo(file.dir, file.target, workspace.MaxPatchBytes)
	if err != nil {
		return err
	}
	if file.change.Operation == "create" {
		temp, tempErr := t.nameInfo(file.dir, file.temp, workspace.MaxPatchBytes)
		if tempErr != nil {
			return tempErr
		}
		if temp.exists {
			if !temp.regular || temp.hash != file.change.NewSHA256 || temp.identity != target.identity || temp.nlink != 2 || target.nlink != 2 {
				return conflictErrorf("invalid linked create recovery artifact for %s", file.change.Path)
			}
			if err := unix.Unlinkat(file.dir.fd, file.temp, 0); err != nil {
				return err
			}
			target, err = t.nameInfo(file.dir, file.target, workspace.MaxPatchBytes)
			if err != nil {
				return err
			}
		}
	} else {
		temp, tempErr := t.nameInfo(file.dir, file.temp, workspace.MaxPatchBytes)
		if tempErr != nil {
			return tempErr
		}
		if temp.exists {
			return conflictErrorf("unexpected update recovery artifact for %s", file.change.Path)
		}
	}
	if !target.regular || target.hash != file.change.NewSHA256 || target.nlink != 1 || target.perm != expectedMode.Perm() {
		return conflictErrorf("installed recovery target changed for %s", file.change.Path)
	}
	file.installIdentity = target.identity
	file.installPerm = expectedMode.Perm()
	file.installReady = true
	return nil
}

func (t *unixApplyTransaction) ensureBackup(file *unixApplyFile, targetState applyFileState) error {
	info, err := t.nameInfo(file.dir, file.backup, workspace.MaxPatchBytes)
	if err != nil {
		return err
	}
	if info.exists {
		if (!t.allowExistingArtifact && !t.ownsArtifact(file, file.backup)) || !info.regular || info.hash != file.change.BaseSHA256 || info.nlink != 1 {
			return conflictErrorf("invalid recovery backup for %s", file.change.Path)
		}
		if targetState == applyFileBase {
			target, targetErr := t.nameInfo(file.dir, file.target, workspace.MaxPatchBytes)
			if targetErr != nil || !target.regular || target.hash != file.change.BaseSHA256 {
				return conflictErrorf("file changed while refreshing backup mode: %s", file.change.Path)
			}
			return t.ensureArtifact(file, file.backup, string(info.data), file.change.BaseSHA256, target.perm)
		}
		return nil
	}
	if targetState == applyFileNew {
		return errors.New("missing recovery backup for installed update")
	}
	target, err := t.nameInfo(file.dir, file.target, workspace.MaxPatchBytes)
	if err != nil {
		return err
	}
	if !target.regular || target.hash != file.change.BaseSHA256 {
		return conflictErrorf("file changed while creating backup: %s", file.change.Path)
	}

	if t.store.rename != nil {
		if err := t.store.rename(t.absName(file, file.target), t.absName(file, file.backup)); err != nil {
			return err
		}
		backup, verifyErr := t.nameInfo(file.dir, file.backup, workspace.MaxPatchBytes)
		if verifyErr != nil || !backup.regular || backup.hash != file.change.BaseSHA256 {
			_ = t.store.rename(t.absName(file, file.backup), t.absName(file, file.target))
			return conflictErrorf("file changed while creating backup: %s", file.change.Path)
		}
		if err := t.ensureArtifact(file, file.target, string(backup.data), file.change.BaseSHA256, backup.perm); err != nil {
			_ = t.store.rename(t.absName(file, file.backup), t.absName(file, file.target))
			return err
		}
		t.markArtifact(file, file.backup)
		return nil
	}
	return t.ensureArtifact(file, file.backup, string(target.data), file.change.BaseSHA256, target.perm)
}

func (t *unixApplyTransaction) ensureArtifact(file *unixApplyFile, name, content, wantHash string, mode os.FileMode) error {
	info, err := t.nameInfo(file.dir, name, workspace.MaxPatchBytes)
	if err != nil {
		return err
	}
	if info.exists {
		if (!t.allowExistingArtifact && !t.ownsArtifact(file, name)) || !info.regular || info.hash != wantHash || info.nlink != 1 {
			return conflictErrorf("transaction artifact changed for %s", file.change.Path)
		}
		fd, err := unix.Openat(file.dir.fd, name, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		f := os.NewFile(uintptr(fd), t.absName(file, name))
		if f == nil {
			_ = unix.Close(fd)
			return errors.New("invalid transaction artifact descriptor")
		}
		defer f.Close()
		var opened unix.Stat_t
		if err := unix.Fstat(fd, &opened); err != nil || opened.Mode&unix.S_IFMT != unix.S_IFREG || uint64(opened.Nlink) != 1 {
			return conflictErrorf("transaction artifact link changed for %s", file.change.Path)
		}
		data, err := io.ReadAll(io.LimitReader(f, workspace.MaxPatchBytes+1))
		if err != nil || len(data) > workspace.MaxPatchBytes || workspace.Hash(data) != wantHash {
			return conflictErrorf("transaction artifact content changed for %s", file.change.Path)
		}
		if err := unix.Fchmod(fd, uint32(mode.Perm())); err != nil {
			return err
		}
		if t.store.syncFile != nil {
			return t.store.syncFile(t.absName(file, name))
		}
		return f.Sync()
	}

	fd, err := unix.Openat(file.dir.fd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, uint32(mode.Perm()))
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), t.absName(file, name))
	if f == nil {
		_ = unix.Close(fd)
		return errors.New("invalid transaction artifact descriptor")
	}
	data := []byte(content)
	n, writeErr := f.Write(data)
	if writeErr == nil && n != len(data) {
		writeErr = io.ErrShortWrite
	}
	if writeErr == nil {
		var created unix.Stat_t
		if statErr := unix.Fstat(fd, &created); statErr != nil {
			writeErr = statErr
		} else if created.Mode&unix.S_IFMT != unix.S_IFREG || uint64(created.Nlink) != 1 {
			writeErr = conflictErrorf("transaction artifact link changed for %s", file.change.Path)
		}
	}
	if writeErr == nil {
		writeErr = f.Chmod(mode.Perm())
	}
	if writeErr == nil {
		if t.store.syncFile != nil {
			writeErr = t.store.syncFile(t.absName(file, name))
		} else {
			writeErr = f.Sync()
		}
	}
	closeErr := f.Close()
	if writeErr != nil {
		_ = unix.Unlinkat(file.dir.fd, name, 0)
		return writeErr
	}
	if closeErr != nil {
		_ = unix.Unlinkat(file.dir.fd, name, 0)
		return closeErr
	}
	t.markArtifact(file, name)
	return nil
}

func (t *unixApplyTransaction) artifactKey(file *unixApplyFile, name string) string {
	return file.dir.rel + "\x00" + name
}

func (t *unixApplyTransaction) ownsArtifact(file *unixApplyFile, name string) bool {
	return t.ownedArtifacts[t.artifactKey(file, name)]
}

func (t *unixApplyTransaction) markArtifact(file *unixApplyFile, name string) {
	t.ownedArtifacts[t.artifactKey(file, name)] = true
}

func (t *unixApplyTransaction) Install(index int) error {
	file := &t.files[index]
	state, _, err := t.targetState(file)
	if err != nil {
		return err
	}
	if state == applyFileNew {
		return t.validateInstalledTarget(file)
	}
	if !file.installReady {
		return errors.New("transaction install artifact was not captured")
	}
	artifact, err := t.nameInfo(file.dir, file.temp, workspace.MaxPatchBytes)
	if err != nil {
		return err
	}
	if !artifact.regular || artifact.hash != file.change.NewSHA256 || artifact.nlink != 1 || artifact.perm != file.installPerm || artifact.identity != file.installIdentity {
		return conflictErrorf("transaction install artifact changed for %s", file.change.Path)
	}
	if file.change.Operation == "create" {
		if state != applyFileAbsent {
			return conflictErrorf("create target appeared before install: %s", file.change.Path)
		}
		if t.store.link != nil {
			err = t.store.link(t.absName(file, file.temp), t.absName(file, file.target))
		} else {
			err = unix.Linkat(file.dir.fd, file.temp, file.dir.fd, file.target, 0)
		}
		if err != nil {
			return err
		}
		if err := unix.Unlinkat(file.dir.fd, file.temp, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return err
		}
		return t.validateInstalledTarget(file)
	}
	if state != applyFileBase {
		return conflictErrorf("update target changed before install: %s", file.change.Path)
	}
	if t.store.rename != nil {
		err = t.store.rename(t.absName(file, file.temp), t.absName(file, file.target))
	} else {
		err = unix.Renameat(file.dir.fd, file.temp, file.dir.fd, file.target)
	}
	if err != nil {
		return err
	}
	return t.validateInstalledTarget(file)
}

func (t *unixApplyTransaction) validateInstalledTarget(file *unixApplyFile) error {
	target, err := t.nameInfo(file.dir, file.target, workspace.MaxPatchBytes)
	if err != nil {
		return err
	}
	if !file.installReady {
		// Applied replay opens a fresh transaction after artifacts were cleaned.
		// Rebind only to a standalone reviewed-content target; its current mode is
		// allowed to reflect a later explicit user chmod.
		if !target.regular || target.hash != file.change.NewSHA256 || target.nlink != 1 {
			return conflictErrorf("applied file is no longer standalone reviewed content: %s", file.change.Path)
		}
		file.installIdentity = target.identity
		file.installPerm = target.perm
		file.installReady = true
		return nil
	}
	if !target.regular || target.hash != file.change.NewSHA256 || target.nlink != 1 || target.perm != file.installPerm || target.identity != file.installIdentity {
		return conflictErrorf("installed file identity or mode changed: %s", file.change.Path)
	}
	return nil
}

func (t *unixApplyTransaction) Rollback(index int) error {
	file := &t.files[index]
	state, _, err := t.targetState(file)
	if err != nil {
		return err
	}
	if file.change.Operation == "create" {
		if state == applyFileNew {
			return unix.Unlinkat(file.dir.fd, file.target, 0)
		}
		// An independently created target is never removed by rollback.
		return nil
	}
	backup, err := t.nameInfo(file.dir, file.backup, workspace.MaxPatchBytes)
	if err != nil {
		return err
	}
	if !backup.exists {
		if state == applyFileBase || state == applyFileOther || state == applyFileAbsent {
			return nil
		}
		return fmt.Errorf("missing recovery backup for %s", file.change.Path)
	}
	if !backup.regular || backup.hash != file.change.BaseSHA256 || backup.nlink != 1 {
		return fmt.Errorf("invalid recovery backup for %s", file.change.Path)
	}
	if state == applyFileOther {
		// Preserve the concurrent user edit. Cleanup removes only transaction
		// artifacts after rollback has restored every transaction-owned target.
		return nil
	}
	if state == applyFileBase {
		target, targetErr := t.nameInfo(file.dir, file.target, workspace.MaxPatchBytes)
		if targetErr != nil {
			return targetErr
		}
		if target.regular && target.hash == file.change.BaseSHA256 && target.nlink == 1 {
			return nil
		}
	}
	freshBackup, err := t.nameInfo(file.dir, file.backup, workspace.MaxPatchBytes)
	if err != nil {
		return err
	}
	if !freshBackup.regular || freshBackup.hash != file.change.BaseSHA256 || freshBackup.nlink != 1 || freshBackup.identity != backup.identity || freshBackup.perm != backup.perm {
		return fmt.Errorf("recovery backup changed before restore for %s", file.change.Path)
	}
	if t.store.rename != nil {
		if state != applyFileAbsent {
			if err := unix.Unlinkat(file.dir.fd, file.target, 0); err != nil && !errors.Is(err, unix.ENOENT) {
				return err
			}
		}
		err = t.store.rename(t.absName(file, file.backup), t.absName(file, file.target))
	} else {
		err = unix.Renameat(file.dir.fd, file.backup, file.dir.fd, file.target)
	}
	if err != nil {
		return err
	}
	restored, verifyErr := t.nameInfo(file.dir, file.target, workspace.MaxPatchBytes)
	if verifyErr == nil && restored.regular && restored.hash == file.change.BaseSHA256 && restored.nlink == 1 && restored.identity == backup.identity && restored.perm == backup.perm {
		return nil
	}
	recreateErr := t.ensureArtifact(file, file.backup, string(backup.data), file.change.BaseSHA256, backup.perm)
	return errors.Join(conflictErrorf("restored file identity or mode changed: %s", file.change.Path), verifyErr, recreateErr)
}

func (t *unixApplyTransaction) Cleanup(index int) error {
	file := &t.files[index]
	var cleanupErr error
	for _, artifact := range []struct {
		name string
		hash string
	}{{file.temp, file.change.NewSHA256}, {file.backup, file.change.BaseSHA256}} {
		info, err := t.nameInfo(file.dir, artifact.name, workspace.MaxPatchBytes)
		if err != nil {
			cleanupErr = errors.Join(cleanupErr, err)
			continue
		}
		if !info.exists {
			continue
		}
		if !info.regular || info.hash != artifact.hash {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("refusing to remove changed transaction artifact %s", t.absName(file, artifact.name)))
			continue
		}
		if err := unix.Unlinkat(file.dir.fd, artifact.name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			cleanupErr = errors.Join(cleanupErr, err)
		}
	}
	return cleanupErr
}

func (t *unixApplyTransaction) SyncFileDir(index int) error {
	return t.syncDir(t.files[index].dir)
}

func (t *unixApplyTransaction) SyncAll() error {
	dirs := make([]*unixApplyDir, 0, len(t.dirs))
	for _, dir := range t.dirs {
		dirs = append(dirs, dir)
	}
	sort.Slice(dirs, func(i, j int) bool {
		if len(dirs[i].rel) == len(dirs[j].rel) {
			return dirs[i].rel < dirs[j].rel
		}
		return len(dirs[i].rel) > len(dirs[j].rel)
	})
	for _, dir := range dirs {
		if err := t.syncDir(dir); err != nil {
			return err
		}
	}
	return nil
}

func (t *unixApplyTransaction) syncDir(dir *unixApplyDir) error {
	if t.store.syncDir != nil {
		return t.store.syncDir(dir.abs)
	}
	err := unix.Fsync(dir.fd)
	if errors.Is(err, unix.EINVAL) {
		return nil
	}
	return err
}

func (t *unixApplyTransaction) ValidateBindings() error {
	freshRoot, err := unixOpenAbsoluteDir(t.rootPath)
	if err != nil {
		return err
	}
	defer unix.Close(freshRoot)
	identity, err := unixFDIdentity(freshRoot)
	if err != nil || identity != t.root.identity {
		return errors.New("workspace root binding changed")
	}
	for rel, held := range t.dirs {
		if rel == "" {
			continue
		}
		fd, err := unixOpenDirPath(freshRoot, rel)
		if err != nil {
			return err
		}
		current, statErr := unixFDIdentity(fd)
		_ = unix.Close(fd)
		if statErr != nil || current != held.identity {
			return fmt.Errorf("workspace directory binding changed: %s", rel)
		}
	}
	return nil
}

func (t *unixApplyTransaction) VerifyAllNew() error {
	for i := range t.files {
		if err := t.validateInstalledTarget(&t.files[i]); err != nil {
			return err
		}
	}
	return nil
}

func (t *unixApplyTransaction) targetState(file *unixApplyFile) (applyFileState, os.FileMode, error) {
	info, err := t.nameInfo(file.dir, file.target, workspace.MaxPatchBytes)
	if err != nil {
		return applyFileOther, 0, err
	}
	if !info.exists {
		return applyFileAbsent, 0, nil
	}
	if !info.regular {
		return applyFileOther, 0, nil
	}
	if info.hash == file.change.NewSHA256 {
		return applyFileNew, info.perm, nil
	}
	if info.hash == file.change.BaseSHA256 {
		return applyFileBase, info.perm, nil
	}
	return applyFileOther, info.perm, nil
}

func (t *unixApplyTransaction) nameInfo(dir *unixApplyDir, name string, limit int) (unixNameInfo, error) {
	var stat unix.Stat_t
	if err := unix.Fstatat(dir.fd, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return unixNameInfo{}, nil
		}
		return unixNameInfo{}, err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return unixNameInfo{exists: true}, nil
	}
	fd, err := unix.Openat(dir.fd, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return unixNameInfo{}, err
	}
	f := os.NewFile(uintptr(fd), filepath.Join(dir.abs, name))
	if f == nil {
		_ = unix.Close(fd)
		return unixNameInfo{}, errors.New("invalid workspace file descriptor")
	}
	var opened unix.Stat_t
	if err := unix.Fstat(fd, &opened); err != nil {
		_ = f.Close()
		return unixNameInfo{}, err
	}
	if opened.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = f.Close()
		return unixNameInfo{exists: true}, nil
	}
	data, readErr := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	closeErr := f.Close()
	if readErr != nil {
		return unixNameInfo{}, readErr
	}
	if closeErr != nil {
		return unixNameInfo{}, closeErr
	}
	if len(data) > limit {
		return unixNameInfo{exists: true, regular: true}, errors.New("workspace transaction file exceeds size limit")
	}
	return unixNameInfo{
		exists:   true,
		regular:  true,
		hash:     workspace.Hash(data),
		perm:     os.FileMode(opened.Mode & 0o777),
		data:     data,
		nlink:    uint64(opened.Nlink),
		identity: unixFileIdentity{dev: uint64(opened.Dev), ino: uint64(opened.Ino)},
	}, nil
}

func (t *unixApplyTransaction) absName(file *unixApplyFile, name string) string {
	return filepath.Join(file.dir.abs, name)
}

func unixFDIdentity(fd int) (unixFileIdentity, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return unixFileIdentity{}, err
	}
	return unixFileIdentity{dev: uint64(stat.Dev), ino: uint64(stat.Ino)}, nil
}

// unixOpenAbsoluteDir resolves every absolute path component through the
// previously opened directory descriptor. O_NOFOLLOW therefore applies to all
// ancestors, not only to the workspace root leaf.
func unixOpenAbsoluteDir(path string) (int, error) {
	if !filepath.IsAbs(path) {
		return -1, errors.New("workspace root must be absolute")
	}
	current, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, err
	}
	clean := filepath.Clean(path)
	if clean == "/" {
		return current, nil
	}
	for _, part := range strings.Split(strings.TrimPrefix(clean, "/"), "/") {
		if part == "" || part == "." || part == ".." {
			_ = unix.Close(current)
			return -1, errors.New("unsafe workspace root component")
		}
		next, openErr := unix.Openat(current, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		_ = unix.Close(current)
		if openErr != nil {
			return -1, openErr
		}
		current = next
	}
	return current, nil
}

func unixOpenDirPath(rootFD int, rel string) (int, error) {
	current, err := unix.Dup(rootFD)
	if err != nil {
		return -1, err
	}
	for _, part := range strings.Split(rel, "/") {
		next, openErr := unix.Openat(current, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		_ = unix.Close(current)
		if openErr != nil {
			return -1, openErr
		}
		current = next
	}
	return current, nil
}
