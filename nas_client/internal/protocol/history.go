package protocol

// ManifestPage is ordered by object ID; a page may be shortened by the
// server's metadata byte budget even if there is a continuation cursor.
type ManifestPage struct {
	Objects    []Descriptor `json:"objects"`
	NextCursor *string      `json:"next_cursor"`
}
