package orchestrator

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"log"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/pty"
	"github.com/Ppvnx/StackBoard_Server/internal/tasks"
)

// PRD peer review (lib/review.ts): up to PRDReviewMaxRounds FRESH, independent reviewer sessions, each
// one pass. finish_review_round commits the round's edits and chains to the next round while the PRD
// keeps changing; an untouched PRD (solid) or the round cap ends it.

// hashPRD: sha1 of the TRIMMED corpus — a bare re-save's trailing newline is not a change.
func hashPRD(content string) string {
	sum := sha1.Sum([]byte(jsTrim(content)))
	return hex.EncodeToString(sum[:])
}

// reviewCorpus: the single PRD (fresh), or a phased mission's whole doc set joined with "\n\0\n".
func (o *Orchestrator) reviewCorpus(projectID int64) string {
	paths := o.missionDocPaths(projectID)
	if len(paths) == 0 {
		prd, _ := o.readPRD(projectID, true)
		return prd
	}
	parts := make([]string, len(paths))
	for i, p := range paths {
		parts[i], _ = o.readProjectDoc(projectID, p)
	}
	return strings.Join(parts, "\n\u0000\n")
}

// startReviewRound spawns a fresh reviewer for one round (`<title>-review-r<N>`) and delivers its
// kickoff at once.
func (o *Orchestrator) startReviewRound(projectID, round, maxRounds int64) (int64, error) {
	if err := o.d.Worktrees.ProvisionCapturing(bg, projectID); err != nil {
		return 0, err
	}
	t := o.task(projectID)
	if t == nil {
		return 0, errors.New("project not found")
	}
	a := o.agent("reviewer")
	prdPath := orDefaultPRD(o.ensurePRDPath(projectID))
	o.enqueueMessage(projectID, o.reviewKickoff(prdPath, round, maxRounds, o.missionDocPaths(projectID)))
	opts := stageOpts(a, "reviewer")
	opts.AutoTitle = tasks.SessionTitleFor(t) + "-review-r" + itoa(round)
	run, err := o.start(projectID, opts)
	if err != nil {
		return 0, err
	}
	o.deliverKickoff(projectID, run)
	return run, nil
}

// startReview snapshots the corpus as round 1's baseline and launches the first reviewer.
func (o *Orchestrator) startReview(projectID int64) (int64, error) {
	h := hashPRD(o.reviewCorpus(projectID))
	o.updateProject(projectID, func(m *ProjectMeta) {
		m.Review = &ReviewState{Round: 1, MaxRounds: PRDReviewMaxRounds, Status: "running", BaselineHash: h}
	})
	return o.startReviewRound(projectID, 1, PRDReviewMaxRounds)
}

// RoundResult is finishReviewRound's answer.
type RoundResult struct {
	Done    bool   `json:"done"`
	Round   int64  `json:"round"`
	Changed bool   `json:"changed"`
	Message string `json:"message"`
}

// finishReviewRound ends the current round: commit its edits, stop the calling session (interactive
// claude never self-exits), then finish — parked so a page visit cannot auto-resume the reviewer — or
// chain to a fresh round once the old PTY has EXITED (spawning sooner strands the kickoff).
func (o *Orchestrator) finishReviewRound(projectID int64, runID *int64) (*RoundResult, error) {
	t, meta := o.project(projectID)
	if meta == nil || meta.Review == nil {
		return nil, errors.New("no review is in progress for this project")
	}
	review := *meta.Review
	docs := o.missionDocPaths(projectID)
	after := o.reviewCorpus(projectID)
	changed := hashPRD(after) != review.BaselineHash
	if changed {
		if len(docs) > 0 {
			msg := "docs: PRD review round " + itoa(review.Round) + " for " + t.JiraKey
			for _, p := range docs {
				o.commitMission(projectID, p, msg)
			}
		} else if _, err := o.writePRD(projectID, after); err != nil {
			return nil, err
		}
	}
	summary := "PRD review round " + itoa(review.Round) + ": no changes — the PRD held up."
	if changed {
		summary = "PRD review round " + itoa(review.Round) + ": revised the PRD (changes committed)."
	}
	o.record(projectID, 0, "review_round", summary, map[string]any{"round": review.Round, "changed": changed})
	o.stop(runIDOf(runID), pty.StopOpts{Silent: true, KeepWorktreeProcesses: true})
	if !changed || review.Round >= review.MaxRounds {
		end := "solid"
		if changed {
			end = "max_rounds"
		}
		done := review
		done.Status, done.EndReason = "done", end
		o.updateProject(projectID, func(m *ProjectMeta) { m.Review = &done })
		_ = o.d.Tasks.SetAutoResumeSuppressed(bg, projectID, true)
		o.notify(projectID, "auto_start", t.JiraKey+": PRD review done — ready to start building")
		msg := "Round " + itoa(review.Round) + " complete — no changes needed, the PRD is solid. Review done."
		if changed {
			msg = "Round " + itoa(review.Round) + " complete — changes committed; reached the " + itoa(review.MaxRounds) + "-round limit. Review done."
		}
		return &RoundResult{true, review.Round, changed, msg}, nil
	}
	next := review.Round + 1
	chained := review
	chained.Round, chained.BaselineHash = next, hashPRD(after)
	o.updateProject(projectID, func(m *ProjectMeta) { m.Review = &chained })
	startNext := func() {
		if _, err := o.startReviewRound(projectID, next, review.MaxRounds); err != nil {
			log.Printf("[orchestrator] review round %d for %s: %v", next, t.JiraKey, err)
		}
	}
	if runID != nil {
		o.onceExited(*runID, startNext)
	} else {
		startNext()
	}
	return &RoundResult{false, review.Round, changed, "Round " + itoa(review.Round) + " complete — changes committed. Starting independent round " +
		itoa(next) + " of " + itoa(review.MaxRounds) + "."}, nil
}
