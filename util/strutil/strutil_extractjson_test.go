package strutil

import (
	"encoding/json"
	"testing"
)

type sampleSpec struct {
	Nodes []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Task string `json:"task"`
	} `json:"nodes"`
}

func TestExtractJSON_Robustness(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int // expected node count
	}{
		{
			name: "plain object",
			raw:  `{"nodes":[{"id":"n1","name":"a","task":"t"}]}`,
			want: 1,
		},
		{
			name: "wrapped in prose",
			raw:  `好的，这是分解结果：{"nodes":[{"id":"n1","name":"a","task":"t"}]} 以上。`,
			want: 1,
		},
		{
			name: "markdown fenced",
			raw:  "```json\n{\"nodes\":[{\"id\":\"n1\",\"name\":\"a\",\"task\":\"t\"}]}\n```",
			want: 1,
		},
		{
			name: "raw newline inside string value",
			raw:  "{\"nodes\":[{\"id\":\"n1\",\"name\":\"a\",\"task\":\"line1\nline2\tend\"}]}",
			want: 1,
		},
		{
			name: "trailing comma",
			raw:  `{"nodes":[{"id":"n1","name":"a","task":"t"},]}`,
			want: 1,
		},
		{
			name: "BOM prefix",
			raw:  "\ufeff{\"nodes\":[{\"id\":\"n1\",\"name\":\"a\",\"task\":\"t\"}]}",
			want: 1,
		},
		{
			name: "array top-level",
			raw:  `["a","b","c"]`,
			want: 3, // interpreted as nodes length? no — use a different struct
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "array top-level" {
				var arr []string
				if err := ExtractJSON(tc.raw, &arr); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(arr) != tc.want {
					t.Fatalf("got %d items, want %d", len(arr), tc.want)
				}
				return
			}
			var spec sampleSpec
			if err := ExtractJSON(tc.raw, &spec); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(spec.Nodes) != tc.want {
				t.Fatalf("got %d nodes, want %d", len(spec.Nodes), tc.want)
			}
		})
	}
}

func TestExtractJSON_PreservesValidJSON(t *testing.T) {
	raw := `{"nodes":[{"id":"n1","name":"héllo","task":"任务\n含换行"}]}`
	var spec sampleSpec
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		t.Fatalf("baseline valid JSON failed: %v", err)
	}
	var got sampleSpec
	if err := ExtractJSON(raw, &got); err != nil {
		t.Fatalf("ExtractJSON failed on valid JSON: %v", err)
	}
	if got.Nodes[0].Task != "任务\n含换行" {
		t.Fatalf("task not preserved: %q", got.Nodes[0].Task)
	}
}

func TestSanitizeJSONStrings_NoOpOnValid(t *testing.T) {
	in := `{"a":"b"}`
	if out := sanitizeJSONStrings(in); out != in {
		t.Fatalf("changed valid json: %q -> %q", in, out)
	}
}

// LLM 常在中文文本里直接写 "交付中" 这类强调引号而不转义，
// 会被判成字符串提前结束（invalid character ... after object key:value pair）。
func TestRepairJSONBareQuotes(t *testing.T) {
	cases := []struct {
		name        string
		in          string
		want        string
		wantChanged bool
		wantParse   bool
	}{
		{
			name:      "合法 JSON 无操作",
			in:        `{"task":"已脱离\"交付中\"状态"}`,
			want:      `{"task":"已脱离\"交付中\"状态"}`,
			wantParse: true,
		},
		{
			name:        "中文强调引号",
			in:          `{"task":"确认界面是否已脱离"交付中"状态"}`,
			want:        `{"task":"确认界面是否已脱离\"交付中\"状态"}`,
			wantChanged: true,
			wantParse:   true,
		},
		{
			name:        "连续引号",
			in:          `{"task":"他说"你好""}`,
			want:        `{"task":"他说\"你好\""}`,
			wantChanged: true,
			wantParse:   true,
		},
		{
			name:      "结构字符不被误改",
			in:        `{"nodes":[{"id":"n1"},{"id":"n2"}],"ok":true}`,
			want:      `{"nodes":[{"id":"n1"},{"id":"n2"}],"ok":true}`,
			wantParse: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, changed := RepairJSONBareQuotes(tc.in)
			if changed != tc.wantChanged {
				t.Errorf("changed = %v, want %v", changed, tc.wantChanged)
			}
			if got != tc.want {
				t.Errorf("repaired = %q, want %q", got, tc.want)
			}
			var v map[string]any
			if err := json.Unmarshal([]byte(got), &v); (err == nil) != tc.wantParse {
				t.Errorf("parse ok = %v, want %v (err=%v)", err == nil, tc.wantParse, err)
			}
		})
	}
}

func TestExtractJSON_RepairsBareQuotes(t *testing.T) {
	cases := []struct{ name, raw, want string }{
		{
			name: "中文强调引号",
			raw:  `{"task":"确认界面是否已脱离"交付中"状态"}`,
			want: `确认界面是否已脱离"交付中"状态`,
		},
		{
			name: "裸引号加裸换行",
			raw:  "{\"task\":\"第一行\"交付中\"\n第二行\"}",
			want: "第一行\"交付中\"\n第二行",
		},
		{
			name: "说明文字包裹",
			raw:  "决策如下：\n" + `{"task":"确认"交付中"状态"}` + "\n以上。",
			want: `确认"交付中"状态`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out struct {
				Task string `json:"task"`
			}
			if err := ExtractJSON(tc.raw, &out); err != nil {
				t.Fatalf("ExtractJSON failed: %v", err)
			}
			if out.Task != tc.want {
				t.Errorf("task = %q, want %q", out.Task, tc.want)
			}
		})
	}
}

func TestExtractJSON_StillRejectsGarbage(t *testing.T) {
	var out struct {
		Task string `json:"task"`
	}
	if err := ExtractJSON(`这不是 JSON 而且说想发帖`, &out); err == nil {
		t.Fatal("unrepairable input must still fail")
	}
}
