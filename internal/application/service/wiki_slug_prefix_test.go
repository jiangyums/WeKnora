package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
)

func TestNormalizeWikiSlugCharset(t *testing.T) {
	cases := []struct{ in, want string }{
		{"concept/funü rujiang tiaojian", "concept/funv-rujiang-tiaojian"},
		{"entity/shi'er-lian", "entity/shi-er-lian"},
		{"entity/wang-judé", "entity/wang-jude"},
		{"concept/gongchanzhuyi-lian'aiguan", "concept/gongchanzhuyi-lian-aiguan"},
		{"concept/fünu-koushou-shi", "concept/fvnu-koushou-shi"},
		{"concept/funü laodong  baohu", "concept/funv-laodong-baohu"},
		{"entity/zhongxudui-xumulián", "entity/zhongxudui-xumulian"},
		{"concept/中文-slug", "concept/中文-slug"},
		{"  entity/Upper-Case  ", "entity/upper-case"},
	}
	for _, tc := range cases {
		if got := normalizeWikiSlugCharset(tc.in); got != tc.want {
			t.Errorf("normalizeWikiSlugCharset(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got := normalizeWikiSlug("concept/funü rujiang tiaojian", types.WikiPageTypeConcept); got != "concept/funv-rujiang-tiaojian" {
		t.Errorf("normalizeWikiSlug = %q", got)
	}
	if got := normalizeWikiSlug("event/1953 jiehun", types.WikiPageTypeEntity); got != "entity/1953-jiehun" {
		t.Errorf("normalizeWikiSlug wrong prefix = %q", got)
	}
}

func TestNormalizeWikiSlugPrefix(t *testing.T) {
	cases := []struct {
		slug, pageType, want string
	}{
		{"concept/baicai-xiajiao", types.WikiPageTypeEntity, "entity/baicai-xiajiao"},
		{"event/1953-jiehun", types.WikiPageTypeEntity, "entity/1953-jiehun"},
		{"event/chen-xiaohui-1952-jinjiang", types.WikiPageTypeConcept, "concept/chen-xiaohui-1952-jinjiang"},
		{"entity/ok", types.WikiPageTypeEntity, "entity/ok"},
		{"concept/ok", types.WikiPageTypeConcept, "concept/ok"},
		{"bare-slug", types.WikiPageTypeEntity, "entity/bare-slug"},
		{"", types.WikiPageTypeEntity, ""},
	}
	for _, tc := range cases {
		if got := normalizeWikiSlugPrefix(tc.slug, tc.pageType); got != tc.want {
			t.Errorf("normalizeWikiSlugPrefix(%q, %q) = %q, want %q", tc.slug, tc.pageType, got, tc.want)
		}
	}
}

func TestNormalizeWikiSlugPrefixLoose(t *testing.T) {
	// A recognized entity/concept prefix may be a reused cross-type page and
	// must survive the post-stabilization pass.
	if got := normalizeWikiSlugPrefixLoose("concept/confucius", types.WikiPageTypeEntity); got != "concept/confucius" {
		t.Errorf("cross-type page slug rewritten: %q", got)
	}
	if got := normalizeWikiSlugPrefixLoose("entity/kong-zi", types.WikiPageTypeEntity); got != "entity/kong-zi" {
		t.Errorf("same-type slug rewritten: %q", got)
	}
	if got := normalizeWikiSlugPrefixLoose("event/1953-jiehun", types.WikiPageTypeEntity); got != "entity/1953-jiehun" {
		t.Errorf("unknown prefix not normalized: %q", got)
	}
	if got := normalizeWikiSlugPrefixLoose("summary/x", types.WikiPageTypeEntity); got != "summary/x" {
		t.Errorf("system prefix rewritten: %q", got)
	}
}

func TestStabilizeExtractedIdentitiesFixesWrongSlugPrefix(t *testing.T) {
	svc := &wikiIngestService{}
	got := svc.stabilizeExtractedIdentities(context.Background(), "kb-1", types.WikiPageTypeEntity,
		[]extractedItem{{Name: "白菜下窖", Slug: "concept/baicai-xiajiao"}}, nil, nil, &WikiBatchContext{})
	if len(got) != 1 || got[0].Slug != "entity/baicai-xiajiao" {
		t.Fatalf("stabilized = %#v, want entity/baicai-xiajiao", got)
	}
	got = svc.stabilizeExtractedIdentities(context.Background(), "kb-1", types.WikiPageTypeConcept,
		[]extractedItem{{Name: "妇女入疆条件", Slug: "concept/funü rujiang tiaojian"}}, nil, nil, &WikiBatchContext{})
	if len(got) != 1 || got[0].Slug != "concept/funv-rujiang-tiaojian" {
		t.Fatalf("stabilized charset = %#v, want concept/funv-rujiang-tiaojian", got)
	}
}

func TestStabilizeExtractedIdentitiesPreservesCrossTypeExactTarget(t *testing.T) {
	svc := &wikiIngestService{}
	got := svc.stabilizeExtractedIdentities(context.Background(), "kb-1", types.WikiPageTypeEntity,
		[]extractedItem{{Name: "孔子", Slug: "entity/kong-zi"}}, nil,
		map[string]string{"entity/kong-zi": "concept/confucius"}, &WikiBatchContext{})
	if len(got) != 1 || got[0].Slug != "concept/confucius" {
		t.Fatalf("cross-type exact target was rewritten: %#v", got)
	}
}

func TestRemapSlugUpdatesFixesUnknownPrefixOnly(t *testing.T) {
	svc := &wikiIngestService{}
	out := svc.remapSlugUpdatesByIdentity(context.Background(), "kb-1", map[string][]SlugUpdate{
		"event/1953-jiehun": {{
			Slug: "event/1953-jiehun", Type: types.WikiPageTypeEntity,
			Item: extractedItem{Name: "1953年结婚", Slug: "event/1953-jiehun"},
		}},
		"concept/confucius": {{
			Slug: "concept/confucius", Type: types.WikiPageTypeEntity,
			Item: extractedItem{Name: "孔子", Slug: "concept/confucius"},
		}},
	}, &WikiBatchContext{})
	if _, ok := out["entity/1953-jiehun"]; !ok {
		t.Fatalf("unknown prefix not normalized in remap: %#v", out)
	}
	if _, ok := out["concept/confucius"]; !ok {
		t.Fatalf("cross-type reuse slug was rewritten in remap: %#v", out)
	}
}
