Verify feature {feature_id}: {title}. {^action_card}Its PR has been reviewed and MERGED — you are the post-merge gate that decides whether this card is actually Done.{/action_card}{#action_card}This is an ACTION card — its worker performed an external effect (deploy/submit/publish) and you are the gate that confirms the OBSERVABLE EXTERNAL STATE is real (hit the URL, query the submission/status, read the published version). Git sync matters only if the check needs the repo.{/action_card}

{^action_card}First sync to the merged state: `git fetch origin`, then check out the project's FEATURE branch tip (detached is fine, e.g. `git checkout --detach origin/{base_branch}`) — cards merge THERE, not into the repo default, so the repo default does NOT contain this work so you verify what actually landed — not this branch's stale copy.{/action_card}

{#asset_card}This is an ASSET card: verify by EXPERIENCING the artifact (view/play it), against the acceptance check and the design doc if one exists.{/asset_card}

Acceptance check to RUN (not just read):
{verification}

{#prd_path}If the check needs the running product, the PRD at `{prd_path}` (## Deployment) says how to run/reach it.{/prd_path}

{#design_path}The approved UI design doc is at `{design_path}` — when the check exercises UI, compare what you actually SEE against the designed screens/states; a delivered UI that deviates from the design doc is a FAIL.{/design_path}

Run it, then call report_verification with passed + a short summary. Do NOT fix anything — you are the gate, not the worker. passed=true advances the card to Done automatically (unblocking dependent cards); passed=false bounces it back to a worker to fix forward.