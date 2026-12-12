//go:build linux && cgo

package state

/*
#include <string.h>

// Public sqlite3_vfs ABI (versions 1-3). The amalgamation linked by
// go-sqlite3 supplies these symbols; no system SQLite headers or library.
typedef struct sqlite3_file sqlite3_file;
typedef struct sqlite3_vfs VFS;
typedef void (*Syscall)(void);
struct sqlite3_vfs {
    int iVersion, szOsFile, mxPathname;
    VFS *pNext;
    const char *zName;
    void *pAppData;
    int (*xOpen)(VFS*, const char*, sqlite3_file*, int, int*);
    int (*xDelete)(VFS*, const char*, int);
    int (*xAccess)(VFS*, const char*, int, int*);
    int (*xFullPathname)(VFS*, const char*, int, char*);
    void *(*xDlOpen)(VFS*, const char*);
    void (*xDlError)(VFS*, int, char*);
    void (*(*xDlSym)(VFS*, void*, const char*))(void);
    void (*xDlClose)(VFS*, void*);
    int (*xRandomness)(VFS*, int, char*);
    int (*xSleep)(VFS*, int);
    int (*xCurrentTime)(VFS*, double*);
    int (*xGetLastError)(VFS*, int, char*);
    int (*xCurrentTimeInt64)(VFS*, long long*);
    int (*xSetSystemCall)(VFS*, const char*, Syscall);
    Syscall (*xGetSystemCall)(VFS*, const char*);
    const char *(*xNextSystemCall)(VFS*, const char*);
};
extern VFS *sqlite3_vfs_find(const char*);
extern int sqlite3_vfs_register(VFS*, int);

// The unix VFS opens the DB, journal, WAL and SHM with O_NOFOLLOW, but
// normally resolves symlinks *before* open, losing the directory pin and
// following a substituted database. Preserve only our literal fd paths.
static int pinnedPath(VFS *v, const char *name, int n, char *out) {
    const char prefix[] = "/proc/self/fd/";
    if (strncmp(name, prefix, sizeof(prefix)-1) != 0) return 14; // SQLITE_CANTOPEN
    const char *fd = name + sizeof(prefix)-1;
    size_t digits = strspn(fd, "0123456789");
    if (!digits || strcmp(fd+digits, "/state.db") || strlen(name) >= n) return 14;
    strcpy(out, name);
    return 0;
}
static int registerPinned(void) {
    static VFS pinned;
    VFS *base = sqlite3_vfs_find("unix");
    if (!base || base->iVersion != 3) return 1;
    pinned = *base;
    pinned.pNext = NULL;
    pinned.zName = "rag-pinned";
    pinned.xFullPathname = pinnedPath;
    return sqlite3_vfs_register(&pinned, 0);
}
*/
import "C"

import "sync"

var registerVFS = sync.OnceValue(func() bool { return C.registerPinned() == 0 })
