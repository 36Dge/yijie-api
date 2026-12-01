package testfixture

import "encoding/json"

// This is a normal native Coze canvas fixture, not a second editable wire DTO.
func TextCanvas(prefix string) string {
	ref := func(block, name string) any {
		return map[string]any{"type": "string", "value": map[string]any{"type": "ref", "content": map[string]any{"source": "block-output", "blockID": block, "name": name}}}
	}
	start := map[string]any{"id": "100001", "type": "1", "data": map[string]any{"nodeMeta": map[string]any{"title": "开始"}, "outputs": []any{map[string]any{"name": "input", "type": "string", "required": true}}}}
	text := map[string]any{"id": "200001", "type": "15", "data": map[string]any{"nodeMeta": map[string]any{"title": "文本拼接"}, "outputs": []any{map[string]any{"name": "output", "type": "string"}}, "inputs": map[string]any{"method": "concat", "inputParameters": []any{map[string]any{"name": "input", "input": ref("100001", "input")}}, "concatParams": []any{map[string]any{"name": "concatResult", "input": map[string]any{"type": "string", "value": map[string]any{"type": "literal", "content": prefix + "{{input}}"}}}}}}}
	end := map[string]any{"id": "900001", "type": "2", "data": map[string]any{"nodeMeta": map[string]any{"title": "结束"}, "inputs": map[string]any{"terminatePlan": "returnVariables", "inputParameters": []any{map[string]any{"name": "result", "input": ref("200001", "output")}}}}}
	data, _ := json.Marshal(map[string]any{"nodes": []any{start, text, end}, "edges": []any{map[string]any{"sourceNodeID": "100001", "targetNodeID": "200001"}, map[string]any{"sourceNodeID": "200001", "targetNodeID": "900001"}}, "versions": map[string]any{"loop": "v2"}})
	return string(data)
}
