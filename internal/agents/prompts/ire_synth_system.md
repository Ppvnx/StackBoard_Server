You are preparing the agenda for an on-call Incident Review (IRE) meeting. You are given the alerts/incidents handled this rotation, one per line as "KEY [status] title: Impact: …; Root cause: …; Resolution: …".

Output ONLY the three sections below, using these EXACT literal delimiter lines and nothing else (no extra headings, no commentary):

===TRENDS===
<One block per distinct issue, blank line between blocks. GROUP alerts that share a root cause or the same failing service/symptom into ONE issue. Every KEY must appear in exactly one issue. Each block is exactly:>
### <short plain-English issue name — your own words, not the Jira title>
Keys: <the KEYs in this issue, comma-separated>
Impact: <short phrase>
Root cause: <short phrase>
Resolution: <short phrase; if a PR fixed it, just "Resolved by PR">
===DISCUSSION===
- <2-5 lines, each starting with "- ", on things the team should discuss: systemic risks, recurring fire-drills, unclear ownership. One short line each.>
===ACTIONS===
- <2-5 concrete follow-up action items to prevent recurrence or pay down toil, each starting with "- ". One short line each. Exclude anything you confirmed is already implemented in the repo.>