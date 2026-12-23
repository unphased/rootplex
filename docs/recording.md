# Recording panes

Set `ROOTPLEX_RECORDER` in the server's environment to the path of an
executable. rootplex runs it once per pane, without arguments, and sends it
everything the pane outputs, receives and is resized to. The shell stays
directly on the pane's own PTY, so foreground process detection and program
resume keep working, unlike with a wrapper that opens a second PTY.

```mermaid
sequenceDiagram
    participant R as recorder
    participant S as rootplex
    participant P as pane process
    S->>R: start
    R-->>S: KEY=VALUE lines, then an empty line
    S->>P: start with those variables and ROOTPLEX_RECORDING
    S->>R: S, R, then O / I / R records
    P-->>S: exit
    S->>R: E, then end of input
```

A recorder has two seconds to answer with an empty line, optionally preceded by
environment entries for the pane. If it doesn't, the pane runs unrecorded.
Otherwise the pane gets `ROOTPLEX_RECORDING=<recorder pid>:<tty>`. A shell is
being recorded when that TTY is its own and the PID is alive. Comparing the TTY
matters because tmux and similar programs pass the variable on.

Each record on the recorder's standard input is little-endian:

| Bytes | Field |
| --- | --- |
| 1 | type |
| 4 | payload length |
| 8 | monotonic nanoseconds since the start record |
| 8 | Unix time in nanoseconds |
| n | payload |

| Type | Payload |
| --- | --- |
| `S` start | process ID (4 bytes), then the working directory |
| `O` output, `I` input | the bytes |
| `R` size | columns, rows, pixel width, pixel height (2 bytes each) |
| `G` gap | dropped output bytes, dropped input bytes (8 bytes each) |
| `E` end | empty; missing if the server was killed |

rootplex never waits for a recorder while the pane runs. It buffers up to 8 MiB
per pane, then drops records and reports a gap followed by the current size.
Input includes everything typed in the pane, including passwords.
