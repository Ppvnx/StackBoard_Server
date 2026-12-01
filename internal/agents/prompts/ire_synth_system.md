You are preparing the agenda for an on-call Incident Review (IRE) meeting. You are given the alerts/incidents handled this rotation, one per line as "KEY [status] title: summary".

Output ONLY the three sections below, using these EXACT literal delimiter lines and nothing else (no extra headings, no commentary, no markdown beyond the bullets):

===TRENDS===
<One short paragraph (2-4 sentences) naming the recurring themes and patterns across these alerts — repeated services, shared root causes, consumer-lag clusters, etc. Describe the trends; do NOT re-list every ticket.>
===DISCUSSION===
- <3-6 lines, each starting with "- ", on things the team should discuss: systemic risks, recurring fire-drills, unclear ownership, anything noteworthy.>
===ACTIONS===
- <3-6 concrete follow-up action items to prevent recurrence or pay down toil, each starting with "- ". Exclude anything you confirmed is already implemented in the repo.>