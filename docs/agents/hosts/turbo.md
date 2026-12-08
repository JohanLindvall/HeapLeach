# Turbo

`turbo.go` is a Share row for single files and `/a/<id>` albums. Single
files use `/api/sign?v=<id>` during extraction for their metadata, then sign
again through `Resolve` before each transfer attempt. Album IDs are not file
IDs: the withheld-page signing probe applies only to single-file forms.

An album embeds `ALBUM_ENC_ID` and a complete `FILES` array in its script;
its grid and table are rendered from that array. Recognition requires the
embedded album ID to match the page and the complete literal list to decode.
The reader uses `jsTokens` without executing JavaScript, accepting unquoted
keys and trailing commas while JSON decoding retains escaped Unicode and
whitespace in filenames. Comments, quoted examples, expressions and truncated
lists do not supply album metadata. Decoded data is memoised on the page and
shared by recognition and extraction without mutation.

Each entry names a file ID, filename and exact byte size. Read only this list,
not preview images or download buttons rendered elsewhere. Keep its order,
deduplicate by file ID, apply `opts.maxFiles()` and note a cut with
`fileLimitNote`. The source cap does not limit files already listed in the
album. An empty or missing list reports an explicit error. The page heading
names the job, with `albumTitle` as fallback.

Album entries leave `URL` empty and sign only through `Resolve`, using the
final album origin after redirects. Queuing an album therefore requires no
per-file requests, and a long queue cannot expire its download links. The
signing response's filename takes precedence when the transfer starts.
