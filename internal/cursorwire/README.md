# Cursor AgentService envelope slice

This package handles only the outer framing of opaque messages. It does not
register a provider, parse protobuf, manage credentials, run server-requested
actions, or contact an upstream. No live Cursor acceptance is implied.

The clean-room behavioral reference is codeasier/9router
`build/v0.5.123-patch` at `39a793a282629ad8f1bfd6ce703e5dad26be700a`:
`open-sse/executors/cursor.js#decodeAgentFrames` and
`open-sse/utils/cursorProtobuf.js#wrapConnectRPCFrame`. Each envelope starts
with a flag byte and a four-byte big-endian transmitted length. The AgentService
decoder inflates gzip (bit 0), consumes but does not emit trailers (bit 1), and
may expose multiple data messages per input chunk. Client messages use plain
frames. This is not the separate legacy buffered Cursor decoder.

For malformed streams, the Go boundary deliberately rejects reserved flag bits
and incomplete envelopes at EOF. A stream may carry at most 8,192 envelopes,
32 MiB of transmitted payload and 32 MiB of decoded payload; no individual
payload (wire or decoded) may exceed 4 MiB. Trailers and concatenated gzip
members are subject to the same limits. These limits are local safeguards,
not statements about provider protocol limits. The caller must set deadlines
and close the underlying reader on cancellation.

The checked-in artificial fixture contains no upstream traffic or credentials.
To regenerate, run from this package with the pinned checkout already on disk:

    node testdata/reference.cjs /path/to/9router > /tmp/cursor-frames.json
    diff testdata/frames.json /tmp/cursor-frames.json

The harness verifies both source blob IDs before evaluating the pure framing
functions. It does not load the 9router application or require network access.
