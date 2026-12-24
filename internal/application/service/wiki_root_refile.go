package service

import (
	"context"
	"fmt"
	"strings"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// refileRootMaxLimit bounds one backfill call to one taxonomy planner chunk, so
// a single HTTP request stays within the planner's normal call budget. Operators
// page through the root backlog by calling this endpoint repeatedly with the
// returned cursor.
const refileRootMaxLimit = wikiTaxonomyPlanChunkSize

// WikiRootRefileRequest is the body of POST /knowledgebase/:kb_id/wiki/refile-root.
type WikiRootRefileRequest struct {
	DryRun bool   `json:"dry_run"`
	Cursor string `json:"cursor"`
	Limit  int    `json:"limit"`
	// Force includes pages whose current version was authored by a human or
	// agent. By default only pipeline-authored (or legacy) pages are refiled so
	// a manual folder placement is never churned.
	Force bool `json:"force"`
}

// WikiRootRefileItem describes what the backfill did (or would do) for one
// page. Status is one of: planned, unfiled, applied, skipped, unplanned, error.
type WikiRootRefileItem struct {
	Slug     string   `json:"slug"`
	Title    string   `json:"title"`
	PageType string   `json:"page_type"`
	Status   string   `json:"status"`
	Path     []string `json:"path,omitempty"`
	FolderID string   `json:"folder_id,omitempty"`
	Error    string   `json:"error,omitempty"`
}

// WikiRootRefileResult summarizes one backfill call. NextCursor is empty when
// the root backlog is exhausted; Complete is false when the planner could not
// finish the chunk (call again with the same cursor).
type WikiRootRefileResult struct {
	Processed  int                  `json:"processed"`
	Planned    int                  `json:"planned"`
	Unfiled    int                  `json:"unfiled"`
	Applied    int                  `json:"applied"`
	Skipped    int                  `json:"skipped"`
	Failed     int                  `json:"failed"`
	DryRun     bool                 `json:"dry_run"`
	Complete   bool                 `json:"complete"`
	NextCursor string               `json:"next_cursor"`
	Items      []WikiRootRefileItem `json:"items"`
}

// WikiRootRefiler re-files entity/concept pages left at the wiki root by older
// ingest rounds that froze an incomplete directory plan. It only re-plans
// folders and moves page placement metadata; page content and revisions are
// untouched.
type WikiRootRefiler struct {
	wikiService  interfaces.WikiPageService
	kbService    interfaces.KnowledgeBaseService
	modelService interfaces.ModelService
	wikiRepo     interfaces.WikiPageRepository
}

// NewWikiRootRefiler creates the root-filing maintenance service.
func NewWikiRootRefiler(
	wikiService interfaces.WikiPageService,
	kbService interfaces.KnowledgeBaseService,
	modelService interfaces.ModelService,
	wikiRepo interfaces.WikiPageRepository,
) *WikiRootRefiler {
	return &WikiRootRefiler{
		wikiService:  wikiService,
		kbService:    kbService,
		modelService: modelService,
		wikiRepo:     wikiRepo,
	}
}

// RefileRootPages plans directories for one page of root-level entity/concept
// pages and (unless DryRun) moves them into the resolved folders. It is
// idempotent: moved pages leave the root selection, so a repeated call with the
// same cursor makes progress. tenantID comes from the authenticated request
// context; kbService resolves the KB and its tenant.
func (r *WikiRootRefiler) RefileRootPages(
	ctx context.Context, tenantID uint64, kbID string, req WikiRootRefileRequest,
) (*WikiRootRefileResult, error) {
	if r == nil || r.wikiRepo == nil || r.wikiService == nil || r.kbService == nil || r.modelService == nil {
		return nil, fmt.Errorf("wiki root refiler is not configured")
	}
	limit := req.Limit
	if limit <= 0 {
		limit = refileRootMaxLimit
	}
	if limit > refileRootMaxLimit {
		limit = refileRootMaxLimit
	}

	kb, err := r.kbService.GetKnowledgeBaseByID(ctx, kbID)
	if err != nil {
		return nil, fmt.Errorf("load knowledge base %s: %w", kbID, err)
	}
	if tenantID != 0 && kb.TenantID != tenantID {
		return nil, fmt.Errorf("knowledge base %s does not belong to the caller", kbID)
	}

	pages, err := r.wikiRepo.ListRootPagesForRefile(ctx, kbID, req.Cursor, limit)
	if err != nil {
		return nil, fmt.Errorf("list root wiki pages: %w", err)
	}

	result := &WikiRootRefileResult{
		DryRun: req.DryRun,
		Items:  make([]WikiRootRefileItem, 0, len(pages)),
	}
	if len(pages) == 0 {
		result.Complete = true
		return result, nil
	}
	nextCursor := pages[len(pages)-1].Slug

	updates := make(map[string][]SlugUpdate, len(pages))
	tracked := make([]*types.WikiPage, 0, len(pages))
	for _, page := range pages {
		if page == nil {
			continue
		}
		result.Processed++
		if !req.Force && !wikiPageIsPipelineAuthored(page) {
			result.Skipped++
			result.Items = append(result.Items, WikiRootRefileItem{
				Slug: page.Slug, Title: page.Title, PageType: page.PageType, Status: "skipped",
			})
			continue
		}
		tracked = append(tracked, page)
		updates[page.Slug] = []SlugUpdate{{
			Slug: page.Slug,
			Type: page.PageType,
			Item: extractedItem{
				Name:        page.Title,
				Description: wikiRefileAbout(page),
			},
		}}
	}

	if len(tracked) == 0 {
		result.Complete = true
		result.NextCursor = nextCursor
		return result, nil
	}

	synthesisModelID := ""
	if kb.WikiConfig != nil {
		synthesisModelID = kb.WikiConfig.SynthesisModelID
	}
	if synthesisModelID == "" {
		synthesisModelID = kb.SummaryModelID
	}
	if synthesisModelID == "" {
		return nil, fmt.Errorf("knowledge base %s has no synthesis or summary model configured", kbID)
	}
	chatModel, err := r.modelService.GetChatModel(ctx, synthesisModelID)
	if err != nil {
		return nil, fmt.Errorf("resolve model %s: %w", synthesisModelID, err)
	}

	// Reuse the ingest planner so refiling lands on the exact same frozen tree
	// and coverage rules as new documents. No checkpoint is needed: the HTTP
	// call is one chunk and the cursor is the durable resume point.
	planner := &wikiIngestService{
		wikiService:  r.wikiService,
		modelService: r.modelService,
		stagePolicy:  NewWikiStagePolicyFromEnv(),
	}
	lang := types.LanguageNameFromContext(ctx)
	plan, complete := planner.planBatchTaxonomy(ctx, chatModel, kb, updates, lang, nil)
	result.Complete = complete
	if !complete {
		// Do not advance the cursor: the next call repeats this range so the
		// unplanned pages are not skipped. Pages already moved (if any) are no
		// longer root pages, so retrying is safe.
		nextCursor = req.Cursor
	}

	var folderIDs map[string]string
	if !req.DryRun {
		folderIDs = planner.resolvePlannedFolders(ctx, kb, plan)
	}
	unfiledName := wikiUnfiledFolderName()

	for _, page := range tracked {
		item := WikiRootRefileItem{Slug: page.Slug, Title: page.Title, PageType: page.PageType}
		rawPath, planned := plan[page.Slug]
		if !planned {
			item.Status = "unplanned"
			result.Items = append(result.Items, item)
			continue
		}
		clean := types.CleanWikiCategoryPath(rawPath)
		unfiled := len(clean) == 0
		if unfiled {
			clean = []string{unfiledName}
			result.Unfiled++
		}
		result.Planned++
		item.Path = clean
		if req.DryRun {
			if unfiled {
				item.Status = "unfiled"
			} else {
				item.Status = "planned"
			}
			result.Items = append(result.Items, item)
			continue
		}
		fid := folderIDs[page.Slug]
		if fid == "" {
			item.Status = "error"
			item.Error = "could not resolve folder"
			result.Failed++
			result.Items = append(result.Items, item)
			continue
		}
		moved, moveErr := r.wikiService.MovePage(ctx, kbID, page.Slug, fid)
		if moveErr != nil {
			logger.Warnf(ctx, "wiki root refile: move %s failed: %v", page.Slug, moveErr)
			item.Status = "error"
			item.Error = moveErr.Error()
			result.Failed++
			result.Items = append(result.Items, item)
			continue
		}
		item.Status = "applied"
		item.FolderID = fid
		if moved != nil && len(moved.CategoryPath) > 0 {
			item.Path = moved.CategoryPath
		}
		result.Applied++
		result.Items = append(result.Items, item)
	}

	if complete {
		result.NextCursor = nextCursor
	} else {
		result.NextCursor = req.Cursor
	}
	return result, nil
}

func wikiPageIsPipelineAuthored(page *types.WikiPage) bool {
	if page == nil {
		return false
	}
	source := strings.TrimSpace(page.LastEditSource)
	return source == "" || source == types.WikiEditSourcePipeline
}

func wikiRefileAbout(page *types.WikiPage) string {
	if page == nil {
		return ""
	}
	text := strings.TrimSpace(page.Summary)
	if text == "" {
		var b strings.Builder
		for _, r := range page.Content {
			switch r {
			case '#', '*', '`', '>', '[', ']', '|', '\n', '\r', '\t':
				b.WriteRune(' ')
			default:
				b.WriteRune(r)
			}
		}
		text = strings.Join(strings.Fields(b.String()), " ")
	}
	return previewText(strings.TrimSpace(text), 200)
}
