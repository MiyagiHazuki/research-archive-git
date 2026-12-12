# RAG object format 1

This is the wire and disk identity of immutable objects. It is versioned independently of the SQLite schema and `/api/v1`. Publishing a format does not enable a transfer endpoint: clients must also check `transfers_enabled` before creating a session.

## Identifiers

For a payload of exactly `n` bytes of type `k`, hash the concatenation below with SHA-256. There is no trailing delimiter or newline.

```text
ASCII("rag-object") || 00 || 01 || k:u8 || n:u64be || payload
```

`00` and `01` are single bytes (delimiter and format version). Type tags are `1` Block, `2` File, `3` Tree, `4` Commit. IDs in URLs and JSON are 64 lowercase hexadecimal digits; IDs in binary payloads are the 32 hash bytes. Neither an ID nor ownership of a matching byte string gives access to another user's object. An object reference carries its expected type; a digest of the wrong type never satisfies it.

## Structured payloads

All counts and lengths below are unsigned 64-bit big-endian integers. `str` is a length followed by exactly that many UTF-8 bytes. Time is signed 64-bit Unix nanoseconds (two's-complement, big-endian). `mode` is a two-byte unsigned big-endian integer; only the nine permission bits (`0777`) may be set. No padding, BOM, normalization or trailing bytes. Reject undefined flag/type values, truncated fields, overflow and inconsistent lengths before allocating space for a count. Object metadata payloads are limited to 4 MiB and a single payload to 65,536 entries; more restrictive bounds implied by the encoded size still apply.

| Type | Payload in order | Constraints |
| --- | --- | --- |
| Block | Raw bytes | 1 through 4,194,304 bytes. An empty file has no Blocks. |
| File | `mode, mtime, size, count, (blockID, blockLength)[count]` | Positive Block lengths sum exactly to size with no overflow. Empty files have size and count zero. Order is file order. |
| Tree | `mode, mtime, count, (name:str, kind:u8, childID)[count]` | Children are Files or Trees. Names strictly increase by unsigned UTF-8 byte order; no duplicate names. Empty trees are valid. |
| Commit | `parentCount:u8, parentID[parentCount], rootTreeID, author:str, time, message:str` | Zero or one parent. Author is the NAS username; message is at most 4096 UTF-8 bytes. A restore creates a new Commit whose parent is the current HEAD. |

Tree entry names are 1–255 UTF-8 bytes, with no NUL, `/` or `\`, and cannot be `.` or `..`. They are snapshot data and are never interpreted as server filesystem paths. Object validation also checks child types, graph completeness and a maximum depth of 256 Tree objects (the root is depth 1). Checking graph completeness concerns the chosen snapshot, not all of its ancestors' prunable contents.

## Chunk profile `fastcdc-rag-v1`

Clients scan and chunk files. The server publishes the profile and verifies object identity, size and references. Files of at most 262,144 bytes use a single whole-file Block (except zero-length files); larger files use normalized FastCDC with **min 262,144; target 1,048,576; max 4,194,304 bytes**. EOF emits the remaining nonempty bytes, even below the minimum. A read ending before EOF has no effect on boundaries.

The 256-entry gear table is defined without a platform-dependent PRNG: `gear[i]` is the first eight bytes of `SHA256(ASCII("rag-fastcdc-v1") || 00 || u8(i))`, interpreted as unsigned big-endian. For each candidate chunk reset `h=0`. Include the first `min` bytes without updating `h`. For each following byte `b`, include it, then compute `h = (h << 1) + gear[b]` modulo 2⁶⁴. With `length` measured **after** including `b`, choose `mask=0x1fffff` if `length < target`, otherwise `mask=0x7ffff`. End the chunk when `(h & mask) == 0` or `length == max`. Resume at the following byte with a fresh accumulator. The chunk lengths, not the operating system's read sizes, determine the ordered Block IDs in a File.
