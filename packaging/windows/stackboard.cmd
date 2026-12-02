@echo off
rem M3-F7 (D4) — the `stackboard` CLI on Windows.
rem
rem D2 promises `stackboard stop` from a terminal on a machine with no Node and
rem no toolchain, and it is not a developer convenience: the Manager pool spawns
rem sessions that triage the notification hub THROUGH this CLI, so a packaged
rem machine without it loses an autonomous path with no error a human ever sees.
rem
rem It therefore names the BUNDLED host binary (which is also the CLI) and never
rem resolves anything from PATH. `%~dp0` is this script's own directory with a
rem trailing backslash, so the launcher works from wherever the installer put it
rem and needs no install-time rewriting.
rem
rem `stackboard bundle --os windows` stages this file into the host bundle at
rem `packaging\windows\`; the client's MSI installs it at the install root, puts
rem that root on PATH, and puts the bundle itself beside it in `host\`.
"%~dp0host\bin\StackBoard Server.exe" %*
