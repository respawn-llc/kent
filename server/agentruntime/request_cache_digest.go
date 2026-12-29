package runtime

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"

	"core/server/llm"
	"core/shared/textutil"
)

type promptCacheHash [sha256.Size]byte

type promptCacheRequestSummary struct {
	chunkCount   int
	terminalHash string
	prefixes     []promptCacheHash
}

func (s promptCacheRequestSummary) hashAt(index int) string {
	return hex.EncodeToString(s.prefixes[index][:])
}

func (s promptCacheRequestSummary) HasPrefix(chunkCount int, terminalHash string) bool {
	return chunkCount >= 0 && chunkCount < len(s.prefixes) &&
		s.hashAt(chunkCount) == strings.TrimSpace(terminalHash)
}

// Only the append-only source can vouch for a previously hashed item. A
// pending output, provider-specific edit or replacement can shorten the match.
// Compare every field in promptCacheItemFromResponse before reusing v1 data.
func sameCacheInput(a, b *llm.ResponseItem) bool {
	return a.Type == b.Type &&
		textutil.EqualOptional(a.Role, b.Role) &&
		textutil.EqualOptional(a.MessageType, b.MessageType) &&
		textutil.EqualOptional(a.SourcePath, b.SourcePath) &&
		textutil.EqualOptional(a.Phase, b.Phase) &&
		textutil.EqualOptional(a.ID, b.ID) &&
		textutil.EqualOptional(a.Name, b.Name) &&
		textutil.EqualOptional(a.CallID, b.CallID) &&
		textutil.EqualOptional(a.Content, b.Content) &&
		textutil.EqualOptional(a.CompactContent, b.CompactContent) &&
		textutil.EqualOptional(a.EncryptedContent, b.EncryptedContent) &&
		bytes.Equal(a.ToolPresentation, b.ToolPresentation) &&
		bytes.Equal(a.Arguments, b.Arguments) &&
		bytes.Equal(a.Output, b.Output) &&
		bytes.Equal(a.Raw, b.Raw) &&
		slices.EqualFunc(a.ReasoningSummary, b.ReasoningSummary, func(x, y llm.ReasoningEntry) bool {
			return x.Text == y.Text && textutil.EqualOptional(x.Role, y.Role)
		})
}

func (s *chatStore) matchingPromptCacheItems(items []llm.ResponseItem) (uint64, []promptCacheHash, int) {
	s.mu.RLock()
	source, revision, previous := s.providerItemsSourceLocked(), s.workingSet, s.cachePrefix
	s.mu.RUnlock()
	count := 0
	for i, item := range source.all {
		if i >= len(items) || !sameCacheInput(item, &items[i]) {
			break
		}
		count++
	}
	return revision, previous, count
}

// A standalone request has no history to reuse. The persisted v1 chain starts
// with an empty digest followed by metadata, then one chunk per item.
func (s *chatStore) summarizePromptCacheRequest(req llm.Request) (promptCacheRequestSummary, error) {
	metadata, err := promptCacheMetadataChunk(req)
	if err != nil {
		return promptCacheRequestSummary{}, err
	}
	prefixes := make([]promptCacheHash, len(req.Items)+2)
	copy(prefixes[1][:], extendPromptCacheDigest(prefixes[0][:], metadata))
	var revision uint64
	matched, reused := 0, 0
	if s != nil {
		var previous []promptCacheHash
		revision, previous, matched = s.matchingPromptCacheItems(req.Items)
		if len(previous) >= 2 && previous[1] == prefixes[1] {
			reused = copy(prefixes[2:2+matched], previous[2:])
		}
	}
	for i := reused; i < len(req.Items); i++ {
		chunk, err := promptCacheItemChunk(req.Items[i])
		if err != nil {
			return promptCacheRequestSummary{}, err
		}
		copy(prefixes[i+2][:], extendPromptCacheDigest(prefixes[i+1][:], chunk))
	}
	if s != nil && matched > reused {
		s.mu.Lock()
		if s.workingSet == revision {
			s.cachePrefix = prefixes[: matched+2 : matched+2]
		}
		s.mu.Unlock()
	}
	result := promptCacheRequestSummary{chunkCount: len(prefixes) - 1, prefixes: prefixes}
	result.terminalHash = result.hashAt(result.chunkCount)
	return result, nil
}
