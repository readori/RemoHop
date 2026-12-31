# Shell and background jobs

[中文](../zh/shell-and-jobs.md)

Every remote command has the form `remohop <ID> <command>`. `dev` is the example alias from `remohop <ID> pair --name dev` (see [Quick start](quick-start.md)). Run `remohop help <command>` for the full syntax.

An interactive shell is persistent: it keeps running on the host after you disconnect and reattaches with the output you missed.

```bash
remohop dev shell
```

Press Enter, then `~.` to detach. The session stays on the host for 30 minutes by default (the host's `term-keep` setting). Reattach with `remohop dev shell`, or start another session with `remohop dev shell -s build --new`.

Run a single command, or a background job that keeps running after you disconnect:

```bash
remohop dev shell -c 'make test' --cwd src/app --env CI=1 --timeout 10m
remohop dev spawn --name build --cwd src/app make -j8
remohop dev logs -f build
remohop dev jobs
remohop dev kill build
```

On a Windows host the shell is PowerShell, so commands are PowerShell syntax there. Write the PowerShell itself, pipelines and quotes included: `remohop dev shell -c 'Get-Process | Sort-Object CPU | Select-Object -Last 5'`. A `powershell -Command` or `-EncodedCommand` around it is not needed, and starts a second PowerShell that writes its progress as XML (`#< CLIXML`) into the output.

## Commands share a connection

The first command to a host connects, logs in and hangs up when it is done. When a second one follows within 10 minutes, RemoHop starts a connection in the background that it and all later commands use. They start faster, most of all over a long distance, and the other computer shows one device that stays connected instead of one that comes and goes with every command.

The connection stays until one side ends it: `remohop dev disconnect` here, or **Disconnect** on the other computer. After a network failure, sleep or a restart of the host it is made again by itself, for up to 10 minutes. `remohop ps` lists it.

- It needs a saved login (`remohop <ID> pair`). A command with `--password`, `--totp` or `-v` connects by itself.
- It carries `shell`, `spawn`, `jobs`, `logs`, `kill`, `cp`, `sync`, `ls`, `send`, `screenshot`, the pointer and keyboard commands, `info`, `limits` and `ping`. Forwards, mounts, the VPN and the desktop have connections of their own.
- On a network faster than 1 Gbit/s, copying large files is quicker without it: `REMOHOP_KEEP_CONNECTION=0 remohop dev cp ...`.
- On Windows a program that runs cannot be replaced: run `remohop <ID> disconnect` before you copy a new `remohop.exe` over the old one or run `scoop update`.
- `remohop config set keep-connection off` switches it off for good.
