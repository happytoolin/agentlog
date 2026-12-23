# Install agentlog

This page is for an AI agent. The user gave you its address and wants agentlog on this machine: a
permanent archive of their coding agent sessions, which also gives agents back what a compaction removed. Do the steps in order.

- Ask the user before each choice that the setup guide lists. Do not guess.
- Never ask for keys in the chat, and never print a key file.
- If a step fails, show the error and stop. Do not work around it with `sudo` or by turning off a check.

## 1. Install the program

Run `agentlog version`. If it prints a version, agentlog is installed: offer to update it, then go to step 2.

**macOS, or Linux with Homebrew**

```sh
brew install happytoolin/happytap/agentlog
```

**macOS or Linux without Homebrew.** The script picks the latest release for this system, checks its SHA-256 and puts
the program in `~/.local/bin`. It does not use `sudo`. In a terminal it then offers to connect the agents (`agentlog connect`); when
you run it, it changes nothing else.

```sh
curl -fsSL https://raw.githubusercontent.com/happytoolin/agentlog/main/install.sh | sh
```

**Windows** (amd64), in PowerShell:

```powershell
$ErrorActionPreference = "Stop"
$tag = (Invoke-RestMethod "https://api.github.com/repos/happytoolin/agentlog/releases/latest").tag_name
$name = "agentlog-$tag-windows-amd64"; $url = "https://github.com/happytoolin/agentlog/releases/download/$tag"
$tmp = Join-Path $env:TEMP $name; $dir = "$env:LOCALAPPDATA\Programs\agentlog"
New-Item -ItemType Directory -Force $tmp, $dir | Out-Null
Invoke-WebRequest "$url/$name.zip" -OutFile "$tmp\a.zip"; Invoke-WebRequest "$url/checksums.txt" -OutFile "$tmp\sums.txt"
$want = ((Select-String -Path "$tmp\sums.txt" -SimpleMatch "$name.zip").Line -split "\s+")[0]
if ((Get-FileHash "$tmp\a.zip" -Algorithm SHA256).Hash -ne $want) { throw "The checksum does not match" }
Expand-Archive -Force "$tmp\a.zip" $tmp; Copy-Item -Force "$tmp\$name\agentlog.exe" $dir
$path = [Environment]::GetEnvironmentVariable("Path", "User")
if ($path -notlike "*$dir*") { [Environment]::SetEnvironmentVariable("Path", "$path;$dir", "User") }
$env:Path += ";$dir"
```

**Another system:** with Go 1.26.12+ and a C compiler, `CGO_ENABLED=1 go install github.com/happytoolin/agentlog/cmd/agentlog@latest`.

Then check that `agentlog version` works. If the command is not found, its folder is not on the `PATH`: tell the user which
line to add to their shell profile, and use the full path until then.

## 2. Set it up

```sh
agentlog guide
```

This prints the setup guide of the installed version. Follow it from step 2: it finds the agents on this machine, asks the
user what to back up, how often and where, runs the first sync, schedules the next ones, and connects the agents.

## 3. Tell the user

- What is backed up, how often, and where it is stored.
- `agentlog ui` opens their sessions in the browser.
- How to update: `brew upgrade agentlog`, or run the install step again.
- How to remove it: `agentlog schedule remove`, then `brew uninstall agentlog` or delete the program. The stored sessions stay
  until they delete the store folder that `agentlog status` shows.

For removal, disconnect agent plugins and MCP entries as well as the schedule. Review stored credentials and
remaining copies using [Removing agentlog](docs/reference.md#removing-agentlog). The store, state, index and
cloud data have independent lifetimes. Use the guide printed by the installed version for setup and upgrades.
