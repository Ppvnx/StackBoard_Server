All build cards for this project are Done. Audit whether the delivered system actually satisfies the PRD (round {round} of {max_rounds}).

The approved PRD is the markdown file at `{prd_path}` — read it first. Repos: {repo_names}.

{#contract}The OUTCOME CONTRACT — walk it item by item; each must be genuinely delivered and working:

{contract}
{/contract}

{#design_path}An approved UI design doc is at `{design_path}` — the delivered UI must match its screens/states; deviations are gaps.{/design_path}

Go item by item{^contract} against the PRD's MVP scope + success criteria{/contract}; RUN the product where you can. For each REAL gap, call create_subtask (fresh feature_id like G{round}a, a title, description, verification, depends_on, delivers = the contract ids it closes). If there are NO gaps and the PRD's ## Deployment names a live target, deploy it as the final QA step (run the deploy command, then its health check — the deploy needs no interactive sudo) and treat a failed deploy/health-check as a gap. When done, call finish_audit with delivered=true if nothing's missing and the live health check passes (advances to Done) or delivered=false if you filed gap cards (re-dispatches workers) — and ALWAYS pass `report`: the item-by-item delivery report with what you ran and how the user sees each item working.