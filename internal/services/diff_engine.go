package services

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"
	"time"

	"followupmedium-newsroom/internal/database"
	"followupmedium-newsroom/internal/models"

	"github.com/mmcdole/gofeed"
	"github.com/sirupsen/logrus"
)


type DiffEngine struct {
	redis        *database.Redis
	storyService *StoryService
}

func NewDiffEngine(redis *database.Redis, db *database.MongoDB, storyService *StoryService) *DiffEngine {
	return &DiffEngine{
		redis:        redis,
		storyService: storyService,
	}
}

type DiffResult struct {
	IsNew       bool
	ContentHash string
	DiffType    string // "breaking", "follow_up", "duplicate"
}

// ComputeContentDiff analyzes new content against existing story baseline
func (d *DiffEngine) ComputeContentDiff(storyID string, content string, source models.Source) (*DiffResult, error) {
	startTime := time.Now()
	defer func() {
		logrus.WithFields(logrus.Fields{
			"story_id": storyID,
			"latency":  time.Since(startTime).Milliseconds(),
		}).Debug("Diff computation completed")
	}()

	// Generate content hash
	contentHash := d.generateContentHash(content)

	// Check if this exact content was already processed
	isProcessed, err := d.redis.IsProcessed(storyID, contentHash)
	if err != nil {
		return nil, fmt.Errorf("failed to check processed status: %w", err)
	}

	if isProcessed {
		return &DiffResult{
			IsNew:       false,
			ContentHash: contentHash,
			DiffType:    "duplicate",
		}, nil
	}

	// Get previous content hash for comparison
	previousHash, err := d.redis.GetStoryHash(storyID)
	if err != nil && err.Error() != "redis: nil" {
		return nil, fmt.Errorf("failed to get previous hash: %w", err)
	}

	diffType := d.determineDiffType(content, previousHash == "")

	// Mark as processed and update hash
	if err := d.redis.AddProcessedID(storyID, contentHash); err != nil {
		logrus.WithError(err).Warn("Failed to mark content as processed")
	}

	if err := d.redis.SetStoryHash(storyID, contentHash); err != nil {
		logrus.WithError(err).Warn("Failed to update story hash")
	}

	return &DiffResult{
		IsNew:       true,
		ContentHash: contentHash,
		DiffType:    diffType,
	}, nil
}

func (d *DiffEngine) generateContentHash(content string) string {
	// Normalize content for consistent hashing
	normalized := strings.ToLower(strings.TrimSpace(content))
	hash := sha256.Sum256([]byte(normalized))
	return fmt.Sprintf("%x", hash)
}

func (d *DiffEngine) determineDiffType(content string, isFirstContent bool) string {
	if isFirstContent {
		return "breaking"
	}

	// Simple heuristics for determining diff type
	content = strings.ToLower(content)

	breakingKeywords := []string{
		"breaking", "urgent", "alert", "emergency", "crisis",
		"confirmed", "official", "announced", "declared",
	}

	for _, keyword := range breakingKeywords {
		if strings.Contains(content, keyword) {
			return "breaking"
		}
	}

	return "follow_up"
}

// GetStoryDiffStats returns statistics about story changes
func (d *DiffEngine) GetStoryDiffStats(storyID string) (map[string]interface{}, error) {
	// This could be expanded to include more detailed diff statistics
	hash, err := d.redis.GetStoryHash(storyID)
	if err != nil {
		return nil, err
	}

	return map[string]interface{}{
		"current_hash": hash,
		"last_updated": time.Now(),
		"has_baseline": hash != "",
	}, nil
}

// CheckFollowedStories fetches current RSS headlines for every followed story and
// inserts any new matching item as a Development in the story lifecycle.
// It is intended to run on a periodic schedule (e.g. every 30 minutes).
func (d *DiffEngine) CheckFollowedStories() {
	stories, err := d.storyService.GetAllFollowedStories()
	if err != nil {
		logrus.WithError(err).Error("CheckFollowedStories: failed to load followed stories")
		return
	}

	if len(stories) == 0 {
		logrus.Debug("CheckFollowedStories: no followed stories")
		return
	}

	logrus.WithField("count", len(stories)).Info("CheckFollowedStories: checking followed stories for new developments")

	parser := gofeed.NewParser()
	client := &http.Client{Timeout: 15 * time.Second}

	for _, story := range stories {
		d.checkStory(story, parser, client)
	}
}

// checkStory fetches RSS sources for a single story and adds new developments.
func (d *DiffEngine) checkStory(story models.Story, parser *gofeed.Parser, client *http.Client) {
	storyID := story.ID.Hex()

	for _, src := range story.Sources {
		if src.Type != "rss" || !strings.HasPrefix(src.URL, "http") {
			continue
		}

		req, err := http.NewRequest("GET", src.URL, nil)
		if err != nil {
			continue
		}
		req.Header.Set("User-Agent", "FollowUpMedium/1.0")

		resp, err := client.Do(req)
		if err != nil {
			logrus.WithFields(logrus.Fields{"story_id": storyID, "source": src.URL, "error": err}).
				Warn("CheckFollowedStories: failed to fetch feed")
			continue
		}

		feed, parseErr := parser.Parse(resp.Body)
		resp.Body.Close()
		if parseErr != nil {
			logrus.WithFields(logrus.Fields{"story_id": storyID, "source": src.URL, "error": parseErr}).
				Warn("CheckFollowedStories: failed to parse feed")
			continue
		}

		// keywords for matching: title words
		keywords := d.extractKeywords(story.Title)

		for _, item := range feed.Items {
			if !d.itemMatchesStory(item.Title+" "+item.Description, keywords) {
				continue
			}

			content := strings.TrimSpace(item.Title)
			if item.Description != "" {
				content += "\n\n" + strings.TrimSpace(item.Description)
			}

			diffResult, err := d.ComputeContentDiff(storyID, content, src)
			if err != nil || !diffResult.IsNew {
				continue
			}

			dev := models.Development{
				Content:     content,
				Source:      src,
				ContentHash: diffResult.ContentHash,
				Type:        diffResult.DiffType,
				Metadata:    make(map[string]string),
			}
			if item.PublishedParsed != nil {
				dev.Timestamp = *item.PublishedParsed
			}

			if err := d.storyService.AddDevelopment(storyID, dev); err != nil {
				logrus.WithFields(logrus.Fields{"story_id": storyID, "error": err}).
					Error("CheckFollowedStories: failed to add development")
			} else {
				logrus.WithFields(logrus.Fields{"story_id": storyID, "title": item.Title}).
					Info("CheckFollowedStories: added new development")
			}
		}
	}

	// Update last_checked_at via a lightweight telemetry log — the story doc
	// itself does not carry a last_checked_at field in the current schema, so
	// we record it via the existing telemetry mechanism.
	d.storyService.logTelemetry("check_followed_story", &story.ID, true, "", 0)
}

// extractKeywords returns the meaningful words from a story title.
func (d *DiffEngine) extractKeywords(title string) []string {
	stopWords := map[string]bool{
		"the": true, "a": true, "an": true, "and": true, "or": true,
		"in": true, "on": true, "at": true, "to": true, "for": true,
		"of": true, "is": true, "are": true, "was": true, "were": true,
		"it": true, "its": true, "by": true, "with": true, "as": true,
	}
	words := strings.Fields(strings.ToLower(title))
	keywords := make([]string, 0, len(words))
	for _, w := range words {
		// strip punctuation
		w = strings.Trim(w, ".,!?;:\"'()")
		if len(w) > 2 && !stopWords[w] {
			keywords = append(keywords, w)
		}
	}
	return keywords
}

// itemMatchesStory returns true when at least one keyword appears in the item text.
func (d *DiffEngine) itemMatchesStory(text string, keywords []string) bool {
	lower := strings.ToLower(text)
	for _, kw := range keywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}
