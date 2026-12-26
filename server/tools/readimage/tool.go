package readimage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"core/server/tools"
	"core/shared/imagefileio"
	"core/shared/toolspec"
)

const maxFileSizeBytes = imagefileio.MaxAttachmentBytes
const maxOriginalRasterSizeBytes = imagefileio.MaxReadBytes
const minOptimizationSizeBytes int64 = 100 << 10
const maxDecodedPixels int64 = 16_000_000

const outsideWorkspaceRejectionInstruction = "If it's essential to the task, ask the user to place the file inside the workspace root."

var supportedImageMIMEs = map[string]struct{}{
	"image/png":  {},
	"image/jpeg": {},
	"image/gif":  {},
	"image/webp": {},
}

type Tool struct {
	fileAccess             *tools.FileAccessPolicy
	outsideWorkspaceAudit  OutsideWorkspaceAuditLogger
	rawImageOriginalDetail func() bool
	supported              func() bool
}

type OutsideWorkspaceAudit struct {
	RequestedPath string
	ResolvedPath  string
	Reason        tools.FileAccessReason
}

type OutsideWorkspaceAuditLogger func(OutsideWorkspaceAudit)

type options struct {
	permissions              *tools.WorkspacePermissions
	allowOutsideWorkspace    bool
	outsideWorkspaceApprover tools.FileAccessApprover
	outsideWorkspaceAudit    OutsideWorkspaceAuditLogger
	rawImageOriginalDetail   func() bool
}

func WithWorkspacePermissions(permissions *tools.WorkspacePermissions) Option {
	return func(options *options) { options.permissions = permissions }
}

type Option func(*options)

func WithAllowOutsideWorkspace(allow bool) Option {
	return func(options *options) {
		options.allowOutsideWorkspace = allow
	}
}

func WithOutsideWorkspaceApprover(approver tools.FileAccessApprover) Option {
	return func(options *options) {
		options.outsideWorkspaceApprover = approver
	}
}

func WithOutsideWorkspaceAuditLogger(logger OutsideWorkspaceAuditLogger) Option {
	return func(options *options) {
		options.outsideWorkspaceAudit = logger
	}
}

func WithRawImageOriginalDetail(enabled func() bool) Option {
	return func(options *options) {
		options.rawImageOriginalDetail = enabled
	}
}

type input struct {
	Path string `json:"path" jsonschema_description:"Local filesystem path to a PNG, JPEG, still WebP, still GIF, or PDF file. Relative paths resolve from the workspace root."`
	Raw  bool   `json:"raw,omitempty" jsonschema_description:"Whether to disable image optimization, keep on unless facing issues. Defaults to false."`
}

func StaticContractSource() tools.StaticContractSource {
	return tools.StaticContractSource{ID: toolspec.ToolViewImage, Input: input{}}
}

type contentItem struct {
	Type     string  `json:"type"`
	ImageURL string  `json:"image_url,omitempty"`
	Detail   *string `json:"detail,omitempty"`
	FileData string  `json:"file_data,omitempty"`
	Filename string  `json:"filename,omitempty"`
}

func New(filesystemContext tools.FilesystemContext, supported func() bool, opts ...Option) (*Tool, error) {
	if supported == nil {
		return nil, errors.New("view_image requires the current model capability")
	}
	settings := options{}
	for _, opt := range opts {
		if opt != nil {
			opt(&settings)
		}
	}
	return newTool(filesystemContext, supported, settings)
}

func newTool(filesystemContext tools.FilesystemContext, supported func() bool, settings options) (*Tool, error) {
	fileAccess, err := tools.NewFileAccessPolicy(tools.FileAccessPolicyConfig{
		Permissions:           settings.permissions,
		Context:               filesystemContext,
		Mode:                  tools.FileAccessRead,
		AllowOutsideWorkspace: settings.allowOutsideWorkspace,
		Approver:              settings.outsideWorkspaceApprover,
	})
	if err != nil {
		return nil, err
	}
	return &Tool{
		fileAccess:             fileAccess,
		outsideWorkspaceAudit:  settings.outsideWorkspaceAudit,
		rawImageOriginalDetail: settings.rawImageOriginalDetail,
		supported:              supported,
	}, nil
}

func (t *Tool) Call(ctx context.Context, c tools.Call) (tools.Result, error) {
	if !t.supported() {
		return tools.ErrorResult(c, "view_image is not allowed because this model does not support image/file inputs"), nil
	}

	var in input
	if err := json.Unmarshal(c.Input, &in); err != nil {
		return tools.ErrorResult(c, fmt.Sprintf("invalid input: %v", err)), nil
	}
	requestedPath := strings.TrimSpace(in.Path)
	if requestedPath == "" {
		return tools.ErrorResult(c, "path is required"), nil
	}
	resolvedPath, data, err := t.readAttachmentInput(ctx, requestedPath, in.Raw)
	if err != nil {
		return tools.ErrorResult(c, err.Error()), nil
	}
	return t.prepareAttachment(c, resolvedPath, data, in.Raw)
}

func (t *Tool) readAttachmentInput(ctx context.Context, requestedPath string, raw bool) (string, []byte, error) {
	resolvedPath, err := t.resolvePath(ctx, requestedPath, t.fileAccess.BeginCall())
	if err != nil {
		return "", nil, err
	}

	info, err := statResolvedRegularFile(resolvedPath)
	if err != nil {
		return "", nil, err
	}
	if err := validateAttachmentInputSize(resolvedPath, info.Size(), raw); err != nil {
		return "", nil, err
	}

	data, err := imagefileio.Read(ctx, resolvedPath, maxOriginalRasterSizeBytes)
	if err != nil {
		return "", nil, fmt.Errorf("unable to read file at %q: %w", resolvedPath, err)
	}
	return resolvedPath, data, nil
}

func validateAttachmentInputSize(path string, size int64, raw bool) error {
	pdf := strings.EqualFold(filepath.Ext(path), ".pdf")
	if (pdf || raw) && size > maxFileSizeBytes {
		message := attachmentSizeMessage(path, size)
		if raw && !pdf {
			message += ". raw=true bypasses compression and postprocessing, but the 800 KiB cap still applies; retry without raw=true to allow optimization"
		}
		return errors.New(message)
	}
	if size > maxOriginalRasterSizeBytes {
		return fmt.Errorf("file %q is too large (%d bytes). max readable size is %d bytes (10 MiB). resize or compress the image or PDF and try again", path, size, maxOriginalRasterSizeBytes)
	}
	return nil
}

func attachmentSizeMessage(path string, size int64) string {
	return fmt.Sprintf("file %q is too large (%d bytes). max supported size is %d bytes (800 KiB). compress the image or PDF and try again", path, size, maxFileSizeBytes)
}

func (t *Tool) prepareAttachment(c tools.Call, resolvedPath string, data []byte, raw bool) (tools.Result, error) {
	contentData, contentMIME, err := prepareAttachmentContent(resolvedPath, data, raw)
	if err != nil {
		return tools.ErrorResult(c, err.Error()), nil
	}

	detail := "auto"
	if raw && t.rawImageOriginalDetail != nil && t.rawImageOriginalDetail() {
		detail = "original"
	}
	items, buildErr := buildContentItemsForFile(resolvedPath, contentMIME, contentData, detail)
	if buildErr != nil {
		return tools.ErrorResult(c, buildErr.Error()), nil
	}
	body, marshalErr := json.Marshal(items)
	if marshalErr != nil {
		return tools.Result{}, marshalErr
	}

	result := tools.Result{CallID: c.ID, Name: c.Name, Output: body}
	if contentMIME == "image/webp" && items[0].Type == "input_image" {
		result.WebP = &tools.PreparedWebP{
			Bytes: contentData, OriginalPath: resolvedPath, Raw: raw, Detail: detail,
		}
	}
	return result, nil
}

func prepareAttachmentContent(path string, data []byte, raw bool) ([]byte, string, error) {
	if err := validateAttachmentInputSize(path, int64(len(data)), raw); err != nil {
		return nil, "", err
	}
	content, mimeType, err := prepareFileForAttachment(path, detectFileMIME(path, data), data, raw)
	if err != nil {
		return nil, "", err
	}
	if int64(len(content)) > maxFileSizeBytes {
		return nil, "", errors.New(attachmentSizeMessage(path, int64(len(content))))
	}
	return content, mimeType, nil
}

// NewWebPRecovery uses a fresh read policy with no outside-Workspace approver.
func NewWebPRecovery(filesystem tools.FilesystemContext, permissions *tools.WorkspacePermissions, allowOutsideWorkspace bool) (func(context.Context, string, bool) ([]byte, error), error) {
	reader, err := newTool(filesystem, nil, options{
		permissions: permissions, allowOutsideWorkspace: allowOutsideWorkspace,
	})
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, path string, raw bool) ([]byte, error) {
		resolved, data, err := reader.readAttachmentInput(ctx, path, raw)
		if err != nil {
			return nil, err
		}
		content, mimeType, err := prepareAttachmentContent(resolved, data, raw)
		if err != nil {
			return nil, err
		}
		if mimeType != "image/webp" {
			return nil, errors.New("source no longer prepares as WebP")
		}
		return content, nil
	}, nil
}
func (t *Tool) resolvePath(ctx context.Context, path string, accessCall *tools.FileAccessCall) (string, error) {
	real, err := t.resolvePathTarget(path)
	if err != nil {
		return "", err
	}
	prepared := accessCall.Prepare(ctx, []tools.FileAccessTarget{{
		RequestedPath: path,
		ResolvedPath:  real,
	}})
	if !prepared.IsAllowed() {
		return "", readImageFileAccessFailure(prepared)
	}
	current, err := t.resolvePathTarget(path)
	if err != nil {
		return "", err
	}
	outcome := accessCall.Authorize(ctx, path, current)
	if !outcome.IsAllowed() {
		return "", readImageFileAccessFailure(outcome)
	}
	if prepared.Reason != tools.FileAccessReasonTrustedRoot {
		t.logOutsideWorkspaceApproval(prepared)
	}
	return current, nil
}

func (t *Tool) resolvePathTarget(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("path is required")
	}

	candidate := path
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(t.fileAccess.WorkingDirectory().LexicalPath, candidate)
	}
	candidate = filepath.Clean(candidate)
	abs, err := filepath.Abs(candidate)
	if err != nil {
		return "", fmt.Errorf("resolve absolute path %q: %w", path, err)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("resolve path %q: %w", path, err)
	}
	return filepath.Clean(real), nil
}

func (t *Tool) logOutsideWorkspaceApproval(outcome tools.FileAccessOutcome) {
	if t.outsideWorkspaceAudit == nil {
		return
	}
	t.outsideWorkspaceAudit(OutsideWorkspaceAudit{
		RequestedPath: outcome.Request.RequestedPath,
		ResolvedPath:  outcome.Request.ResolvedPath,
		Reason:        outcome.Reason,
	})
}

func detectFileMIME(path string, data []byte) string {
	if len(data) == 0 {
		return ""
	}
	sniffed := normalizeMIME(http.DetectContentType(data))
	if sniffed != "" && sniffed != "application/octet-stream" {
		return sniffed
	}
	extMIME := normalizeMIME(mime.TypeByExtension(strings.ToLower(filepath.Ext(path))))
	if extMIME != "" {
		return extMIME
	}
	return sniffed
}

func normalizeMIME(raw string) string {
	main := strings.TrimSpace(strings.Split(raw, ";")[0])
	return strings.ToLower(main)
}

func statResolvedRegularFile(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("stat path at %q: %v", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("path %q is not a regular file", path)
	}
	return info, nil
}

func readImageFileAccessFailure(outcome tools.FileAccessOutcome) error {
	path := readImageOutsideWorkspacePath(outcome.Request)
	switch outcome.Kind {
	case tools.FileAccessDeniedOutsideWorkspace:
		return fmt.Errorf("view_image path outside workspace: %s", path)
	case tools.FileAccessDeniedByUser:
		return readImageOutsideWorkspaceUserDenied(outcome.Request, outcome.Commentary)
	case tools.FileAccessApprovalFailed:
		return readImageOutsideWorkspaceApprovalFailed(outcome.Request, outcome.Cause)
	case tools.FileAccessPolicyFailed:
		if outcome.Cause != nil {
			return outcome.Cause
		}
		return errors.New("view_image file access policy failed")
	default:
		return fmt.Errorf("unexpected view_image file access outcome %d", outcome.Kind)
	}
}

func readImageOutsideWorkspaceApprovalFailed(req tools.FileAccessRequest, err error) error {
	path := readImageOutsideWorkspacePath(req)
	reason := ""
	if err != nil {
		reason = strings.TrimSpace(err.Error())
	}
	message := "outside-workspace read approval failed"
	if path != "" {
		message += " for " + path + "."
	} else {
		message += "."
	}
	if reason != "" {
		message += "\nReason: " + reason
	}
	return errors.New(message)
}

type outsideWorkspaceUserDeniedError struct {
	request      tools.FileAccessRequest
	presentation tools.DenialCommentaryPresentation
}

func (e outsideWorkspaceUserDeniedError) Error() string {
	path := readImageOutsideWorkspacePath(e.request)

	var builder strings.Builder
	builder.WriteString("view_image path outside workspace rejected by user")
	if path != "" {
		builder.WriteString(": ")
		builder.WriteString(path)
	}
	builder.WriteString(".")
	builder.WriteString(" User rejected the approval request for this tool call.")
	message := e.presentation.AppendQuoted(builder.String())
	if e.presentation.Value() != nil {
		message += "."
	}
	message += " Do not attempt to circumvent, hack around, or re-execute the same path. Treat this rejection as authoritative."
	if instruction := strings.TrimSpace(outsideWorkspaceRejectionInstruction); instruction != "" {
		message += " " + instruction
	}
	return message
}

func readImageOutsideWorkspaceUserDenied(req tools.FileAccessRequest, commentary *string) error {
	return outsideWorkspaceUserDeniedError{
		request: req, presentation: tools.DenialCommentaryPresentation{Commentary: commentary},
	}
}

func readImageOutsideWorkspacePath(req tools.FileAccessRequest) string {
	if path := strings.TrimSpace(req.ResolvedPath); path != "" {
		return path
	}
	return strings.TrimSpace(req.RequestedPath)
}

func buildContentItemsForFile(path, mimeType string, data []byte, detail string) ([]contentItem, error) {
	if mimeType == "application/pdf" || strings.EqualFold(filepath.Ext(path), ".pdf") {
		filename := filepath.Base(path)
		if strings.TrimSpace(filename) == "" {
			filename = "document.pdf"
		}
		encoded := base64.StdEncoding.EncodeToString(data)
		return []contentItem{{
			Type:     "input_file",
			FileData: "data:application/pdf;base64," + encoded,
			Filename: filename,
		}}, nil
	}

	if strings.HasPrefix(mimeType, "image/") {
		if _, ok := supportedImageMIMEs[mimeType]; !ok {
			return nil, fmt.Errorf("cannot attach image at %q: unsupported image format %q", path, mimeType)
		}
		return rasterContent(mimeType, data, detail), nil
	}

	return nil, fmt.Errorf("unsupported file type at %q: expected an image or PDF", path)
}

func rasterContent(mimeType string, data []byte, detail string) []contentItem {
	return []contentItem{{
		Type:     "input_image",
		ImageURL: dataURLScheme + mimeType + dataURLBase64 + base64.StdEncoding.EncodeToString(data),
		Detail:   &detail,
	}}
}

const (
	dataURLScheme     = "data:"
	dataURLBase64     = ";base64,"
	WebPDataURLPrefix = dataURLScheme + "image/webp" + dataURLBase64
)

func WebPOutput(data []byte, detail string) (json.RawMessage, error) {
	return json.Marshal(rasterContent("image/webp", data, detail))
}
