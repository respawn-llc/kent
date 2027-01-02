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
	"core/shared/config"
	"core/shared/imagefileio"
	"core/shared/toolspec"
)

const maxFileSizeBytes int64 = 800 << 10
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
	supportsDocuments      func() bool
}

type OutsideWorkspaceAudit struct {
	RequestedPath string
	ResolvedPath  string
	Reason        tools.FileAccessReason
}

type OutsideWorkspaceAuditLogger func(OutsideWorkspaceAudit)

type Config struct {
	Access                 tools.FileAccessPolicyConfig
	Supported              func() bool
	SupportsDocuments      func() bool
	RawImageOriginalDetail func() bool
	Audit                  OutsideWorkspaceAuditLogger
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

func New(config Config) (*Tool, error) {
	if config.Supported == nil {
		return nil, errors.New("view_image requires the current model capability")
	}
	fileAccess, err := tools.NewFileAccessPolicy(tools.FileAccessRead, config.Access)
	if err != nil {
		return nil, err
	}
	return &Tool{
		fileAccess:             fileAccess,
		outsideWorkspaceAudit:  config.Audit,
		rawImageOriginalDetail: config.RawImageOriginalDetail,
		supported:              config.Supported,
		supportsDocuments:      config.SupportsDocuments,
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

func (t *Tool) readAttachmentInput(ctx context.Context, path string, raw bool) (string, []byte, error) {
	resolvedPath, err := t.resolvePath(ctx, path)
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
	if contentMIME == "application/pdf" && t.supportsDocuments != nil && !t.supportsDocuments() {
		return tools.ErrorResult(c, fmt.Sprintf("This model does not support PDF attachments. Extract the relevant text from %q or convert the relevant pages to images.", resolvedPath)), nil
	}

	detail := "auto"
	if raw && t.rawImageOriginalDetail != nil && t.rawImageOriginalDetail() {
		detail = "original"
	}
	if contentMIME == "image/webp" {
		return tools.Result{CallID: c.ID, Name: c.Name, WebP: &tools.PreparedWebP{
			Bytes: contentData, OriginalPath: resolvedPath, OriginalDigest: imagefileio.SHA256(data), Raw: raw, Detail: detail,
		}}, nil
	}
	items, buildErr := buildContentItemsForFile(resolvedPath, contentMIME, contentData, detail)
	if buildErr != nil {
		return tools.ErrorResult(c, buildErr.Error()), nil
	}
	body, marshalErr := json.Marshal(items)
	if marshalErr != nil {
		return tools.Result{}, marshalErr
	}

	return tools.Result{CallID: c.ID, Name: c.Name, Output: body}, nil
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

func NewWebPRecovery(access tools.FileAccessPolicyConfig) (func(ctx context.Context, path string, raw bool, originalDigest string) ([]byte, error), error) {
	access.Approver = nil
	policy, err := tools.NewFileAccessPolicy(tools.FileAccessRead, access)
	if err != nil {
		return nil, err
	}
	reader := Tool{fileAccess: policy}
	return func(ctx context.Context, path string, raw bool, originalDigest string) ([]byte, error) {
		resolved, data, err := reader.readAttachmentInput(ctx, path, raw)
		if err != nil {
			var policyFailure *readImagePolicyFailure
			if errors.As(err, &policyFailure) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			return nil, ctx.Err()
		}
		if imagefileio.SHA256(data) != originalDigest {
			return nil, ctx.Err()
		}
		content, mimeType, err := prepareAttachmentContent(resolved, data, raw)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil || mimeType != "image/webp" {
			return nil, nil
		}
		return content, nil
	}, nil
}

func (t *Tool) resolvePath(ctx context.Context, path string) (string, error) {
	candidate, err := t.fileAccess.LexicalPath(path)
	if err != nil {
		return "", err
	}
	real, err := config.ResolveExistingPathRealPath(candidate)
	if err != nil {
		return "", err
	}
	accessCall, prepared := t.fileAccess.PrepareCall(ctx, []tools.FileAccessTarget{{
		RequestedPath: path,
		ResolvedPath:  real,
	}})
	if !prepared.IsAllowed() {
		return "", readImageFileAccessFailure(prepared)
	}
	current, err := config.ResolveExistingPathRealPath(candidate)
	if err != nil {
		return "", err
	}
	outcome := accessCall.Authorize(path, current)
	if !outcome.IsAllowed() {
		return "", readImageFileAccessFailure(outcome)
	}
	if prepared.Reason != tools.FileAccessReasonTrustedRoot {
		t.logOutsideWorkspaceApproval(prepared)
	}
	return current, nil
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
			return &readImagePolicyFailure{outcome.Cause}
		}
		return errors.New("view_image file access policy failed")
	default:
		return fmt.Errorf("unexpected view_image file access outcome %d", outcome.Kind)
	}
}

type readImagePolicyFailure struct{ error }

func (e *readImagePolicyFailure) Unwrap() error { return e.error }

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

func readImageOutsideWorkspaceUserDenied(req tools.FileAccessRequest, commentary *string) error {
	path := readImageOutsideWorkspacePath(req)

	var builder strings.Builder
	builder.WriteString("view_image path outside workspace rejected by user")
	if path != "" {
		builder.WriteString(": ")
		builder.WriteString(path)
	}
	builder.WriteString(".")
	builder.WriteString(" User rejected the approval request for this tool call.")
	message := (tools.DenialCommentaryPresentation{Commentary: commentary}).AppendQuoted(builder.String())
	if commentary != nil {
		message += "."
	}
	message += " Do not attempt to circumvent, hack around, or re-execute the same path. Treat this rejection as authoritative."
	if instruction := strings.TrimSpace(outsideWorkspaceRejectionInstruction); instruction != "" {
		message += " " + instruction
	}
	return errors.New(message)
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
		ImageURL: fmt.Sprintf("data:%s;base64,%s", mimeType, base64.StdEncoding.EncodeToString(data)),
		Detail:   &detail,
	}}
}

func WebPOutput(data []byte, detail string) (json.RawMessage, error) {
	return json.Marshal(rasterContent("image/webp", data, detail))
}
