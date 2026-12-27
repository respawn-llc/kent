package runtime

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"core/server/llm"
	"core/shared/textutil"
)

// The in-memory fingerprints cover the exact items before JSON compaction.
// The v1 lineage itself covers normalized JSON and cannot key byte estimates.
type requestItemFingerprints [][sha256.Size]byte

type promptCacheRequestSummary struct {
	chunkCount   int
	terminalHash string
	declarations *llm.RequestDeclarations
	prefixes     [][sha256.Size]byte
	inputs       requestItemFingerprints
	verified     verifiedInputPrefix
}

// Only the checkpoint and its append-only tail can vouch for a previous
// fingerprint. Inserted outputs or destination-specific edits end the proof.
type verifiedInputPrefix struct {
	store      *chatStore
	workingSet uint64
	count      int
}

func (s *chatStore) verifyInputPrefix(items []llm.ResponseItem) verifiedInputPrefix {
	s.mu.RLock()
	source := s.providerItemsSourceLocked()
	prefix := verifiedInputPrefix{store: s, workingSet: s.workingSet}
	s.mu.RUnlock()
	for i, original := range source.all {
		if i >= len(items) || !sameCacheInput(original, &items[i]) {
			break
		}
		prefix.count++
	}
	return prefix
}

// Compare the exact fields consumed by promptCacheEncoder.project, including
// the non-persisted CustomInput used by the token estimator.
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
		textutil.EqualOptional(a.CustomInput, b.CustomInput) &&
		bytes.Equal(a.ToolPresentation, b.ToolPresentation) &&
		bytes.Equal(a.Arguments, b.Arguments) &&
		bytes.Equal(a.Output, b.Output) &&
		bytes.Equal(a.Raw, b.Raw) &&
		slices.EqualFunc(a.ReasoningSummary, b.ReasoningSummary, func(x, y llm.ReasoningEntry) bool {
			return x.Text == y.Text && textutil.EqualOptional(x.Role, y.Role)
		})
}

func (s promptCacheRequestSummary) hashAt(index int) string {
	return hex.EncodeToString(s.prefixes[index][:])
}

func (s promptCacheRequestSummary) HasPrefix(chunkCount int, terminalHash string) bool {
	return chunkCount >= 0 && chunkCount < len(s.prefixes) &&
		s.hashAt(chunkCount) == strings.TrimSpace(terminalHash)
}

// Standalone requests need the v1 lineage but no retained input fingerprints.
func summarizePromptCacheRequest(req llm.Request) (promptCacheRequestSummary, error) {
	chunks, err := promptCacheChunks(req)
	if err != nil {
		return promptCacheRequestSummary{}, err
	}
	prefixes := make([][sha256.Size]byte, len(chunks)+1)
	for i, chunk := range chunks {
		prefixes[i+1] = extendPromptCacheDigest(prefixes[i], chunk)
	}
	return summaryFromPrefixes(prefixes), nil
}

func summaryFromPrefixes(prefixes [][sha256.Size]byte) promptCacheRequestSummary {
	return promptCacheRequestSummary{
		chunkCount:   len(prefixes) - 1,
		terminalHash: hex.EncodeToString(prefixes[len(prefixes)-1][:]),
		prefixes:     prefixes,
	}
}

func promptCacheChunks(req llm.Request) ([][]byte, error) {
	metadata, err := promptCacheMetadataChunk(req)
	if err != nil {
		return nil, err
	}
	chunks := make([][]byte, len(req.Items)+1)
	chunks[0] = metadata
	var encoder promptCacheEncoder
	for i, item := range req.Items {
		encoder.project(item, nil)
		chunk, err := json.Marshal(encoder.compactFields())
		if err != nil {
			return nil, fmt.Errorf("marshal prompt cache item: %w", err)
		}
		chunks[i+1] = chunk
	}
	return chunks, nil
}

func (s promptCacheRequestSummary) extend(req llm.Request, source *chatStore) (promptCacheRequestSummary, error) {
	// Position zero is the empty digest. Chunk one always covers metadata.
	prefixes := make([][sha256.Size]byte, len(req.Items)+2)
	declarations := req.SnapshotDeclarations(s.declarations)
	if declarations == s.declarations {
		prefixes[1] = s.prefixes[1]
	} else {
		metadata, err := promptCacheMetadataChunk(req)
		if err != nil {
			return promptCacheRequestSummary{}, err
		}
		prefixes[1] = extendPromptCacheDigest(prefixes[0], metadata)
	}
	inputs := make(requestItemFingerprints, len(req.Items))
	var verified verifiedInputPrefix
	if source != nil {
		verified = source.verifyInputPrefix(req.Items)
	}
	start := 0
	if verified.count > 0 && declarations == s.declarations && verified.store == s.verified.store && verified.workingSet == s.verified.workingSet {
		start = min(s.verified.count, verified.count)
		copy(inputs[:start], s.inputs)
		copy(prefixes[2:2+start], s.prefixes[2:])
	}
	encoder := newPromptCacheEncoder()
	for i := start; i < len(req.Items); i++ {
		encoder.project(req.Items[i], &inputs[i])
		if i < len(s.inputs) && prefixes[i+1] == s.prefixes[i+1] && inputs[i] == s.inputs[i] {
			prefixes[i+2] = s.prefixes[i+2]
			continue
		}
		chunk, err := encoder.encode()
		if err != nil {
			return promptCacheRequestSummary{}, err
		}
		prefixes[i+2] = extendPromptCacheDigest(prefixes[i+1], chunk)
	}
	summary := summaryFromPrefixes(prefixes)
	summary.declarations = declarations
	summary.inputs = inputs
	summary.verified = verified
	return summary, nil
}

// A standalone request owns each JSON chunk. Generation can reuse the
// encoding buffer because each chunk is consumed before the next item.
type promptCacheEncoder struct {
	encoded, compact bytes.Buffer
	encoder          *json.Encoder
	fields           promptCacheItem
	raw              [4]promptCacheRawField
	scratch          []byte
}

type promptCacheRawField struct {
	input  json.RawMessage
	target *string
}

func newPromptCacheEncoder() *promptCacheEncoder {
	e := &promptCacheEncoder{}
	e.encoder = json.NewEncoder(&e.encoded)
	return e
}

func (e *promptCacheEncoder) compactFields() *promptCacheItem {
	for _, field := range e.raw {
		*field.target = compactJSONRaw(&e.compact, field.input)
	}
	return &e.fields
}

func (e *promptCacheEncoder) encode() ([]byte, error) {
	e.encoded.Reset()
	if err := e.encoder.Encode(e.compactFields()); err != nil {
		return nil, fmt.Errorf("marshal prompt cache item: %w", err)
	}
	// Encoder appends one newline that is not part of the v1 chunk.
	return e.encoded.Bytes()[:e.encoded.Len()-1], nil
}

func promptCacheMetadataChunk(req llm.Request) ([]byte, error) {
	var structuredOutput *promptCacheStructuredOutput
	if req.StructuredOutput != nil {
		structuredOutput = &promptCacheStructuredOutput{
			Name:        req.StructuredOutput.Name,
			Description: req.StructuredOutput.Description,
			Strict:      req.StructuredOutput.Schema.Strict(),
			Schema:      compactPreparedSchema(req.StructuredOutput.Schema),
		}
	}
	metadata, err := json.Marshal(promptCacheMetadata{
		Model:            req.Model,
		SystemPrompt:     req.SystemPrompt,
		Tools:            promptCacheTools(req.Tools),
		StructuredOutput: structuredOutput,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal prompt cache metadata: %w", err)
	}
	return metadata, nil
}

type promptCacheMetadata struct {
	Model            string                       `json:"model"`
	SystemPrompt     string                       `json:"system_prompt,omitempty"`
	Tools            []promptCacheTool            `json:"tools,omitempty"`
	StructuredOutput *promptCacheStructuredOutput `json:"structured_output,omitempty"`
}

type promptCacheTool struct {
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Schema      string `json:"schema,omitempty"`
}

type promptCacheStructuredOutput struct {
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Strict      bool   `json:"strict,omitempty"`
	Schema      string `json:"schema,omitempty"`
}

type promptCacheItem struct {
	Type             llm.ResponseItemType `json:"type,omitempty"`
	Role             *llm.Role            `json:"role,omitempty"`
	MessageType      *llm.MessageType     `json:"message_type,omitempty"`
	SourcePath       *string              `json:"source_path,omitempty"`
	Phase            *llm.MessagePhase    `json:"phase,omitempty"`
	ID               *string              `json:"id,omitempty"`
	Name             *string              `json:"name,omitempty"`
	CallID           *string              `json:"call_id,omitempty"`
	Content          *string              `json:"content,omitempty"`
	CompactContent   *string              `json:"compact_content,omitempty"`
	ToolPresentation string               `json:"tool_presentation,omitempty"`
	Arguments        string               `json:"arguments,omitempty"`
	Output           string               `json:"output,omitempty"`
	ReasoningSummary []llm.ReasoningEntry `json:"reasoning_summary,omitempty"`
	EncryptedContent *string              `json:"encrypted_content,omitempty"`
	Raw              string               `json:"raw,omitempty"`
}

func promptCacheTools(tools []llm.Tool) []promptCacheTool {
	if len(tools) == 0 {
		return nil
	}
	out := make([]promptCacheTool, 0, len(tools))
	for _, tool := range tools {
		out = append(out, promptCacheTool{
			Name:        tool.Name,
			Description: tool.Description,
			Schema:      compactPreparedSchema(tool.Schema),
		})
	}
	return out
}

// Generation also needs a fingerprint of the original fields before JSON
// compaction. Formatting changes can miss this cache without changing v1.
func (e *promptCacheEncoder) project(item llm.ResponseItem, fingerprint *[sha256.Size]byte) {
	var key *[]byte
	if fingerprint != nil {
		key = &e.scratch
		e.scratch = e.scratch[:0]
	}
	e.fields = promptCacheItem{
		Type:             item.Type,
		Role:             cacheStringField(key, item.Role),
		MessageType:      cacheStringField(key, item.MessageType),
		SourcePath:       cacheStringField(key, item.SourcePath),
		Phase:            cacheStringField(key, item.Phase),
		ID:               cacheStringField(key, item.ID),
		Name:             cacheStringField(key, item.Name),
		CallID:           cacheStringField(key, item.CallID),
		Content:          cacheStringField(key, item.Content),
		CompactContent:   cacheStringField(key, item.CompactContent),
		ReasoningSummary: item.ReasoningSummary,
		EncryptedContent: cacheStringField(key, item.EncryptedContent),
	}
	e.raw = [...]promptCacheRawField{
		{item.ToolPresentation, &e.fields.ToolPresentation},
		{item.Arguments, &e.fields.Arguments},
		{item.Output, &e.fields.Output},
		{item.Raw, &e.fields.Raw},
	}
	if fingerprint == nil {
		return
	}
	cacheStringField(key, &item.Type)
	// A custom tool's token estimate uses its literal input. This extra
	// discriminator stays local and does not change the persisted v1 chunk.
	cacheStringField(key, item.CustomInput)
	for _, summary := range item.ReasoningSummary {
		cacheStringField(key, summary.Role)
		cacheStringField(key, &summary.Text)
	}
	hash := sha256.New()
	var lengths [len(e.raw) * 8]byte
	for i, field := range e.raw {
		binary.BigEndian.PutUint64(lengths[i*8:], uint64(len(field.input)))
	}
	_, _ = hash.Write(lengths[:])
	_, _ = hash.Write(e.scratch)
	for _, field := range e.raw {
		_, _ = hash.Write(field.input)
	}
	hash.Sum(fingerprint[:0])
}

func cacheStringField[T ~string](key *[]byte, field *T) *T {
	if key == nil {
		return field
	}
	if field == nil {
		*key = append(*key, 0)
		return nil
	}
	*key = append(*key, 1)
	*key = binary.AppendUvarint(*key, uint64(len(*field)))
	*key = append(*key, (*field)...)
	return field
}

func compactJSONRaw(compact *bytes.Buffer, raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	// A JSON scalar has no removable internal whitespace. Invalid input
	// also falls back to the original trimmed bytes.
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return string(trimmed)
	}
	compact.Reset()
	if err := json.Compact(compact, trimmed); err == nil {
		return compact.String()
	}
	return string(trimmed)
}

type preparedSchema interface {
	Prepared() bool
	JSON() []byte
}

func compactPreparedSchema(schema preparedSchema) string {
	if !schema.Prepared() {
		return ""
	}
	return compactJSONRaw(&bytes.Buffer{}, json.RawMessage(schema.JSON()))
}

func extendPromptCacheDigest(previous [sha256.Size]byte, chunk []byte) [sha256.Size]byte {
	hash := sha256.New()
	_, _ = hash.Write([]byte{requestCacheDigestVersion})
	_, _ = hash.Write(previous[:])
	length := make([]byte, 8)
	binary.BigEndian.PutUint64(length, uint64(len(chunk)))
	_, _ = hash.Write(length)
	_, _ = hash.Write(chunk)
	var digest [sha256.Size]byte
	hash.Sum(digest[:0])
	return digest
}
