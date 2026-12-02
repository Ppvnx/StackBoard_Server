Review the open PR for feature {feature_id}: {title}.

The card's acceptance criterion, for context (an independent verifier RUNS it after merge — you review the code):
{verification}

{#design_path}The approved UI design doc is at `{design_path}` — for UI changes, deviation from its screens/components/states is a DEFECT (changes requested), not taste.{/design_path}

{#asset_card}This is an ASSET card: the PR's substance is artifact files, not logic. Review by EXPERIENCING the artifact — open/view/play what the branch adds (use your browser/tools), check it against the card's description and the design doc if one exists. Bytes you didn't look at are code you didn't review.{/asset_card}

Find the PR for this worktree's branch (`gh pr view`), let CI settle if the repo has checks (`gh pr checks --watch`), read the full diff, and review it. Merge conflicts with `{base_branch}` are yours to resolve (rebase onto `origin/{base_branch}`, preserve both changes' intent, re-test, force-with-lease push, review the rebased diff) — only an unresolvable semantic collision bounces, with reason="conflict". Changes needed → post the feedback on the PR (`pr(action: "comment", body: "…")`) and call report_pr_review with approved=false + a summary of what must change. Good → merge it (`pr(action: "merge", method: "squash")`), then call report_pr_review with approved=true.

You also decide whether the post-merge verifier is needed. Add skip_verification=true ONLY if the change has no runtime surface (docs/config/comments/pure refactor covered by tests) or you yourself RAN the acceptance check above on this code and it passed — then the card goes straight to Done after the merge. When in doubt, omit it and let the verifier run.