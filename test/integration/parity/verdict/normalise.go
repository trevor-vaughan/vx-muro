package verdict

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
)

// Decode decodes a body that is one JSON value, keeping each number as it was
// written.
func Decode(body []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return v, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return v, errors.New("trailing data after the JSON value")
	}
	return v, nil
}

// objects decodes a body that must be a JSON array of objects.
func objects(body []byte) ([]map[string]any, error) {
	v, err := Decode(body)
	if err != nil {
		return nil, err
	}
	array, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("not a JSON array: %.200s", body)
	}
	rows := make([]map[string]any, len(array))
	for i, r := range array {
		if rows[i], ok = r.(map[string]any); !ok {
			return nil, fmt.Errorf("row %d is not an object", i)
		}
	}
	return rows, nil
}

// Resources is the Norm of a resources query: it drops "resource", sorts tags
// and rows, and renders the rows as JSON (map keys sorted by encoding/json).
func Resources(body []byte) (string, int, error) {
	rows, err := objects(body)
	if err != nil {
		return "", 0, err
	}
	keys := make([]string, len(rows))
	rendered := map[string]string{}
	for i, row := range rows {
		delete(row, "resource")
		if tags, ok := row["tags"].([]any); ok {
			sort.Slice(tags, func(a, b int) bool { return fmt.Sprint(tags[a]) < fmt.Sprint(tags[b]) })
		}
		b, err := json.Marshal(row)
		if err != nil {
			return "", 0, err
		}
		keys[i] = fmt.Sprintf("%v\x00%v\x00%v\x00%d", row["certname"], row["type"], row["title"], i)
		rendered[keys[i]] = string(b)
	}
	sort.Strings(keys)
	var sb strings.Builder
	for _, k := range keys {
		sb.WriteString(rendered[k])
		sb.WriteByte('\n')
	}
	return sb.String(), len(rows), nil
}

// Nodes is the Norm of a facts search: each row as its certname plus, per
// field, whether it is null (timestamps are receive times on two servers), but
// an *_environment field by its value; rows sorted by certname.
func Nodes(body []byte) (string, int, error) {
	rows, err := objects(body)
	if err != nil {
		return "", 0, err
	}
	lines := make([]string, 0, len(rows))
	for _, row := range rows {
		fields := make([]string, 0, len(row))
		for k, val := range row {
			state := "set"
			switch {
			case val == nil:
				state = "null"
			case strings.HasSuffix(k, "_environment"):
				value, err := json.Marshal(val)
				if err != nil {
					return "", 0, err
				}
				state = string(value)
			}
			fields = append(fields, k+"="+state)
		}
		sort.Strings(fields)
		lines = append(lines, fmt.Sprintf("%v %s", row["certname"], strings.Join(fields, ",")))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n"), len(rows), nil
}

// stableFacts are the facts whose values two submissions by one agent agree
// on, so Facts compares them; kernel is a string, vxm_role and vxm_weight are
// the test agents' own string and number, os is structured.
var stableFacts = []string{"kernel", "vxm_role", "vxm_weight", "os"}

// Facts is the Norm of a facts lookup: each row's certname, environment, fact
// name and key set, and the value of a stable fact (other values differ
// between two separately submitted fact sets: uptime, memory); rows sorted. An
// answer without one of the stable facts is an error: two backends that both
// lost or renamed it would otherwise agree with its value never compared.
func Facts(body []byte) (string, int, error) {
	rows, err := objects(body)
	if err != nil {
		return "", 0, err
	}
	lines := make([]string, 0, len(rows))
	missing := slices.Clone(stableFacts)
	for _, row := range rows {
		keys := make([]string, 0, len(row))
		for k := range row {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		line := fmt.Sprintf("%v %v %v %s", row["certname"], row["environment"], row["name"], strings.Join(keys, ","))
		if name, ok := row["name"].(string); ok && slices.Contains(stableFacts, name) {
			value, err := json.Marshal(row["value"])
			if err != nil {
				return "", 0, err
			}
			line += " " + string(value)
			missing = slices.DeleteFunc(missing, func(s string) bool { return s == name })
		}
		lines = append(lines, line)
	}
	if len(missing) > 0 {
		return "", 0, fmt.Errorf("no fact %s", strings.Join(missing, ", "))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n"), len(rows), nil
}
