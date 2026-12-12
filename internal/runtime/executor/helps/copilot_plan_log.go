package helps

import (
	"errors"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

func logCopilotPlanLookup(requestID string, input copilot.AutoRequest, lookup copilot.PlanLookup, elapsed time.Duration, candidate, effective *copilot.AutoSelection, distance *float64, err error) {
	fields := log.Fields{
		"request_id": requestID, "operation": "copilot_plan", "tier": input.Tier,
		"attempts": lookup.Attempts, "elapsed_ms": elapsed.Milliseconds(),
	}
	if lookup.RetryReason != "" {
		fields["retry_reason"] = lookup.RetryReason
	}
	if lookup.Reason != "" {
		fields["reason"] = lookup.Reason
	}
	if lookup.HTTPStatus != 0 {
		fields["http_status"] = lookup.HTTPStatus
	}
	if err != nil {
		var status cliproxyexecutor.StatusError
		if errors.As(err, &status) {
			fields["result_status"] = status.StatusCode()
		}
		var fallback copilot.FusionPlanError
		if errors.As(err, &fallback) {
			fields["fallback"] = "no_available_model"
		}
		log.WithFields(fields).Debug("Copilot plan lookup failed")
		return
	}
	fields["source"] = "upstream"
	if candidate.Scores != nil {
		scores, _ := json.Marshal(candidate.Scores)
		fields["hydra_scores"] = string(scores)
	} else if lookup.ScoresStatus != "" {
		fields["scores_status"] = lookup.ScoresStatus
	}
	if plan := candidate.Plan; plan != nil {
		if lookup.Reason != "" {
			fields["source"] = "catalog_fallback"
		}
		fields["pattern"] = plan.Pattern
		steps := make([]string, 0, len(plan.Steps))
		for _, step := range plan.Steps {
			detail := step.Role + "=" + step.Route.Info.ID
			if step.Effort != "" {
				detail += "(" + step.Effort + ")"
			}
			steps = append(steps, detail)
		}
		fields["steps"] = strings.Join(steps, ",")
		log.WithFields(fields).Debug("Copilot Fusion plan resolved")
		return
	}
	fields["candidate_model"] = candidate.Route.Info.ID
	fields["effective_model"] = effective.Route.Info.ID
	fields["decision"] = "use_candidate"
	if candidate != effective {
		fields["decision"] = "keep_anchor"
	}
	if drift := input.Drift; drift != nil {
		fields["intent"] = drift.Intent
		if drift.Anchor != nil {
			anchor, _ := json.Marshal(drift.Anchor)
			fields["anchor_cap_vector"] = string(anchor)
			fields["turns_since_anchor"] = drift.TurnsSinceAnchor
			fields["current_skip_window"] = *drift.SkipWindow
		}
	}
	if distance != nil {
		fields["drift_distance"] = *distance
		fields["escalate_threshold"] = candidate.Policy.EscalateThreshold
	}
	if candidate.RL.StateToken != "" {
		fields["skip_turns"] = candidate.RL.SkipTurns
	}
	if input.RL.Advance != nil {
		fields["advance"] = *input.RL.Advance
	}
	log.WithFields(fields).Debug("Copilot Auto route evaluated")
}
