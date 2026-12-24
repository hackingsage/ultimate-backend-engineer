# The folder that `ingest` writes and `analytics` reads

`ingest` is the only one who writes. Files never change once a manifest names them. All times are microseconds since 1970 in UTC, all numbers in column files are
little-endian, and all checksums are CRC-32 (IEEE), as in `zlib.crc32`.

## A column file: `<number>.col`

```
"UBECOL01" | pieces, one after the other | footer | checksum of the footer, 4 bytes | length of the footer, 4 bytes | "UBECOL01"
```

The footer is JSON:

```json
{"day": "2026-12-24", "rows": 3,
 "accounts": {"at": 8, "size": 48, "crc": 1},
 "kinds": ["deposit", "transfer"], "currencies": ["INR"],
 "blocks": [{"rows": 3, "min_time": 0, "max_time": 9,
             "columns": {"time": {"at": 56, "size": 3, "crc": 2, "how": "step", "width": 1, "base": 0}}}]}
```

- All rows belong to one UTC `day`. They're sorted by time, then by entry. A block has 1 to 65,536 rows.
- `accounts` is a sorted list of ids, 16 bytes each. The columns `account` and `other_account` hold positions in it, `kind` and `currency` hold positions in the lists of the footer.
- The other columns are `time`, `entry`, `previous` (the account's entry before this one, 0 if none) and `amount` (below zero: money left the account).
- Each number takes `width` bytes: 1, 2, 4 or 8, without a sign. `how` says what it means:
  - `distance`: the value is `base` plus the number.
  - `step`, only for `time`: the first value is `base` plus the first number, which is 0. Each further one is the value before plus its number.
  - `width` 0: every value is `base`, and the piece is empty. For `step` too.
- Adding wraps around at 64 bits, so that every distance fits.
- Pieces follow one another without a gap, in the order accounts, then for each block `time`, `entry`, `previous`, `amount`, `account`, `other_account`, `kind`,
  `currency`. So every byte of the file has a checksum. A reader that only takes some pieces checks those, and the footer.
- A file without rows has an empty `day` and no blocks. `ingest` never adds one, but it's allowed.

A reader refuses what it doesn't know: another first or last word, another `how`, a missing column.

## The manifest: `manifest-<12 digits>.json`

One line of JSON, and a second line with the first one's checksum, as 8 hex digits (without the line break). The one with the highest number counts. A file that it
doesn't name doesn't exist, also if it's there.

```json
{"version": 7,
 "files": [{"name": "12.col", "day": "2026-12-24", "rows": 3, "bytes": 400, "min_time": 0, "max_time": 9, "level": 0}],
 "partitions": [{"next": 5, "last": {"offset": 4, "time": 9, "entry": 12}}],
 "losses": [{"partition": 0, "from": null, "to": 9, "clear_at": null}],
 "holes": [{"from": null, "to": 9, "count": 1}],
 "late": 0}
```

- `files`: `level` says how often the rows were merged.
- `partitions`: the next offset to read, and the last event that was read (`time` is when the broker got it), or `null`.
- `losses` and `holes`: times in which events are missing. `from` is `null` if it has no beginning. `clear_at`: the loss is forgotten once every partition is read up to there.
- `late`: how many events came after their time had been called complete.

## `complete.json`

In the same two lines: `{"version": 7, "complete_until": 9}`, or `null` instead of the time. It's replaced about once a second. Read it **before** the manifest: then the manifest is at least
as new, and the promise holds for it. On Windows, `ingest` can't replace it while somebody reads it, and a reader may be refused for a moment while it's replaced: try again.

## Others

`*.tmp`: being written. `lock`: held by the running `ingest`. `repaired`: an operator's request, removed when it's accepted.
