package mcp

import (
	"strings"
	"testing"
)

// resources.rs: prompts_list_includes_judge_review_and_prompts_get_formats_args
func TestPromptsListIncludesJudgeReviewAndPromptsGetFormatsArgs(t *testing.T) {
	listed, err := callMethod(t, "prompts/list", "")
	if err != nil {
		t.Fatal(err)
	}
	prompts, _ := listed.Get("prompts").AsArray()
	var names []string
	for _, p := range prompts {
		name, _ := p.Get("name").AsString()
		names = append(names, name)
	}
	if strings.Join(names, " ") != "check-inbox handoff triage-asks judge-review" {
		t.Errorf("%q", names)
	}

	text := func(params string) string {
		t.Helper()
		got, err := callMethod(t, "prompts/get", params)
		if err != nil {
			t.Fatalf("%s: %+v", params, err)
		}
		messages, _ := got.Get("messages").AsArray()
		s, _ := messages[0].Get("content").Get("text").AsString()
		return s
	}
	byDefault := text(`{"name":"judge-review"}`)
	for _, words := range []string{"constitution", "decisions", "done"} {
		if !strings.Contains(byDefault, words) {
			t.Errorf("%q has no %q", byDefault, words)
		}
	}
	scoped := text(`{"name":"judge-review","arguments":{"channel":"decisions","subject":"PR #99"}}`)
	if !strings.Contains(scoped, "decisions") || !strings.Contains(scoped, "PR #99") {
		t.Errorf("%q", scoped)
	}
	if _, err := callMethod(t, "prompts/get", `{"name":"missing"}`); err == nil || err.Code != InvalidParams {
		t.Errorf("%+v", err)
	}
}

// resources.rs: resource_uris_from_before_the_rename_still_work
func TestResourceURIsFromBeforeTheRenameStillWork(t *testing.T) {
	for _, uri := range []string{"myllra://inbox", "myller://inbox", "myller://channels/general", "myller://me", "myllra://open"} {
		if _, err := findResource(uri); err != nil {
			t.Errorf("%s: %+v", uri, err)
		}
	}
	for _, uri := range []string{"myller://channels/", "kupan://inbox", "myllra://channels/a/b", "MYLLRA://me", "myllra://me/", ""} {
		if _, err := findResource(uri); err == nil {
			t.Errorf("%s was found", uri)
		}
	}
	if got, _ := findResource("myller://me"); got.fixed == nil || got.fixed.uri != "myllra://me" {
		t.Errorf("%+v", got)
	}
	if got, _ := findResource("myller://channels/general"); got.fixed != nil || got.channel != "general" {
		t.Errorf("%+v", got)
	}
	// An error names the URI as it was sent.
	if _, err := findResource("myller://channels/"); err == nil || err.Message != `Invalid channel resource URI "myller://channels/".` {
		t.Errorf("%+v", err)
	}
}

func TestEachListedResourceCanBeReadAndEachPromptGot(t *testing.T) {
	listed := asValue(t, listResources())
	resources, _ := listed.Get("resources").AsArray()
	if len(resources) != len(resourceTable) || len(resources) != 3 {
		t.Fatalf("%v", listed)
	}
	for _, r := range resources {
		uri, _ := r.Get("uri").AsString()
		if got, err := findResource(uri); err != nil || got.fixed == nil {
			t.Errorf("%s: %+v", uri, err)
		}
		if mime, _ := r.Get("mimeType").AsString(); mime != jsonMime {
			t.Errorf("%s: %v", uri, r)
		}
	}
	templates := asValue(t, listResourceTemplates())
	list, _ := templates.Get("resourceTemplates").AsArray()
	if len(list) != 1 {
		t.Fatalf("%v", templates)
	}
	if template, _ := list[0].Get("uriTemplate").AsString(); !strings.HasPrefix(template, channelPrefix) {
		t.Errorf("%v", templates)
	}
	for _, p := range promptTable {
		if _, err := callMethod(t, "prompts/get", `{"name":"`+p.name+`"}`); err != nil {
			t.Errorf("%s: %+v", p.name, err)
		}
	}
}
