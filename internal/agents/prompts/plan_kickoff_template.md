Plan the delivery of this project. The APPROVED PRD is the markdown file at `{prd_path}` — read it first.

Repos this project is built in: {repo_names}.

{#design_path}An approved UI design doc exists at `{design_path}` — it is the exact UI contract for every UI card; read it after the PRD and scope UI cards along its screens.{/design_path}

{#phase_id}This plans phase {phase_id} of a phased mission — the PRD above covers ONLY this phase. Earlier phases' cards already exist and are delivered: NEVER recreate, modify, or duplicate them (you may name their feature_ids in depends_on — a delivered blocker is already satisfied). Prefix every feature_id you create with "{phase_id}-" (e.g. {phase_id}-F0) so ids stay unique across the whole mission.{/phase_id}

Decompose the PRD into small, dependency-ordered build cards (F0 lays the shared foundation; everything else depends on it). For each card call create_subtask with a stable feature_id, title, description, verification, and depends_on (blocker feature_ids) — create cards in dependency order so each card's blockers already exist. When every card is created, call finalize_plan with the full spec markdown to save the spec and advance the project to Building.