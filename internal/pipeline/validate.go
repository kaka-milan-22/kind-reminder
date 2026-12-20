package pipeline

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"

	"crontab-reminder/internal/executor"
	"crontab-reminder/internal/model"
)

var stepID = regexp.MustCompile(`^[\pL\pN_][\pL\pN_.:-]{0,127}$`)

// EffectiveSteps applies request-local overrides without changing a stored job.
func EffectiveSteps(steps []model.Step, overrides map[string]map[string]any) ([]model.Step, error) {
	out := slices.Clone(steps)
	if len(overrides) == 0 {
		return out, nil
	}
	matched := 0
	for i, step := range out {
		ov, ok := overrides[step.StepID]
		if !ok {
			continue
		}
		matched++
		var config map[string]json.RawMessage
		if err := json.Unmarshal(step.Config, &config); err != nil || config == nil || ov == nil {
			return nil, errors.New("override requires a config object")
		}
		for k, v := range ov {
			switch k {
			case "type", "step_id", "order_index", "retry", "timeout", "continue_on_error":
				return nil, errors.New("override may only change config fields")
			}
			if v == nil {
				continue
			}
			raw, err := json.Marshal(v)
			if err != nil {
				return nil, errors.New("invalid override value")
			}
			config[k] = raw
		}
		raw, err := json.Marshal(config)
		if err != nil {
			return nil, errors.New("invalid override config")
		}
		out[i].Config = raw
	}
	if matched != len(overrides) {
		return nil, errors.New("override references an unknown step_id")
	}
	return out, nil
}

func Validate(steps []model.Step) error {
	if len(steps) == 0 {
		return errors.New("steps must contain at least one step")
	}
	positions := make(map[string]int, len(steps))
	for i, st := range steps {
		switch {
		case !stepID.MatchString(st.StepID):
			return fmt.Errorf("steps[%d].step_id must be a valid identifier (1-128 characters)", i)
		case positions[st.StepID] != 0:
			return fmt.Errorf("steps[%d].step_id is duplicated", i)
		case st.Timeout < 0 || st.Timeout > 86400:
			return fmt.Errorf("steps[%d].timeout must be between 0 and 86400 seconds", i)
		case st.Retry < 0 || st.Retry > 10:
			return fmt.Errorf("steps[%d].retry must be between 0 and 10", i)
		}
		positions[st.StepID] = i + 1
	}
	prior := make(map[string]bool, len(steps))
	for _, st := range Ordered(steps) {
		if err := executor.ValidateConfig(st, prior); err != nil {
			return fmt.Errorf("steps[%d]: %w", positions[st.StepID]-1, err)
		}
		prior[st.StepID] = true
	}
	return nil
}
