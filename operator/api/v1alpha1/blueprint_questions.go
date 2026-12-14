package v1alpha1

import (
	"encoding/json"
	"fmt"

	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

func (q *BlueprintQuestions) UnmarshalJSON(data []byte) error {
	var fields map[string]apixv1.JSON
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	raw, ok := fields["questions"]
	if !ok || string(raw.Raw) == "null" {
		return fmt.Errorf("questions document requires a questions array")
	}
	var questions []map[string]apixv1.JSON
	if err := json.Unmarshal(raw.Raw, &questions); err != nil {
		return fmt.Errorf("questions must be an array of objects: %w", err)
	}
	for _, question := range questions {
		if question == nil {
			return fmt.Errorf("questions must be an array of objects")
		}
	}
	delete(fields, "questions")
	q.Questions, q.ExtraFields = questions, fields
	return nil
}

func (q BlueprintQuestions) MarshalJSON() ([]byte, error) {
	fields := make(map[string]apixv1.JSON, len(q.ExtraFields)+1)
	for key, value := range q.ExtraFields {
		fields[key] = value
	}
	questions := q.Questions
	if questions == nil {
		questions = []map[string]apixv1.JSON{}
	}
	data, err := json.Marshal(questions)
	if err != nil {
		return nil, err
	}
	fields["questions"] = apixv1.JSON{Raw: data}
	return json.Marshal(fields)
}
