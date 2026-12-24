package main

// fileInfo is what the manifest knows about a column file.
type fileInfo struct {
	Name    string `json:"name"`
	Day     string `json:"day"`
	Rows    int    `json:"rows"`
	Bytes   int64  `json:"bytes"`
	MinTime int64  `json:"min_time"`
	MaxTime int64  `json:"max_time"`
	Level   int    `json:"level"` // how often its rows have been merged
}

// ANCHOR: manifest

// manifest is the whole truth: which files count, and how far we've read. What isn't in it doesn't exist.
type manifest struct {
	Version    int64           `json:"version"`
	Files      []fileInfo      `json:"files"`
	Partitions []partitionInfo `json:"partitions"`
	Losses     []loss          `json:"losses"`
	Holes      []hole          `json:"holes"`
	Late       int64           `json:"late"` // events that came after their time had been called complete
}

// ANCHOR_END: manifest

type partitionInfo struct {
	Next int64     `json:"next"`
	Last *lastRead `json:"last"` // null: nothing read yet
}

// lastRead is how we recognise the broker: another one has something else at this offset, or nothing.
type lastRead struct {
	Offset int64 `json:"offset"`
	Time   int64 `json:"time"` // when the broker got it
	Entry  int64 `json:"entry"`
}

// loss is a stretch of a partition that the broker deleted before we read it.
type loss struct {
	Partition int     `json:"partition"`
	From      *int64  `json:"from"` // null: since always
	To        int64   `json:"to"`
	ClearAt   []int64 `json:"clear_at"` // null, or: forget it once every partition is saved up to here
}

// hole is a time in which entries of accounts are missing. Overlapping ones are joined.
type hole struct {
	From  *int64 `json:"from"` // null: since always
	To    int64  `json:"to"`
	Count int64  `json:"count"`
}
