package mcpapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/r4r1ty-tech/AIstudydevb2bsaas/internal/logx"
	"github.com/r4r1ty-tech/AIstudydevb2bsaas/internal/moodle"
)

// AssignSubmitInput — аргументы moodle_assign_submit.
type AssignSubmitInput struct {
	CMID     int64  `json:"cmid" jsonschema:"id модуля задания (cmid) в курсе Moodle"`
	FilePath string `json:"file_path" jsonschema:"путь к локальному файлу внутри MOODLE_MCP_UPLOAD_DIR для загрузки в задание Moodle"`
	Confirm  bool   `json:"confirm,omitempty" jsonschema:"обязательно true: загрузить файл и отправить задание в Moodle"`
}

// AssignSubmitOutput — результат moodle_assign_submit. Секретов здесь нет.
type AssignSubmitOutput struct {
	CMID      int64  `json:"cmid"`
	FileName  string `json:"file_name"`
	Size      int64  `json:"size"`
	Status    string `json:"status"`
	Submitted bool   `json:"submitted"`
}

// registerAssignmentTools добавляет сдачу задания Moodle: загрузка локального
// файла в draft-зону и отправка формы savesubmission. Write-инструмент
// выключен без MOODLE_MCP_ALLOW_WRITES=1 и требует confirm=true.
func registerAssignmentTools(s *mcp.Server, sess *Session) {
	mcp.AddTool(s, &mcp.Tool{
		Name:  "moodle_assign_submit",
		Title: "Сдать задание Moodle",
		Description: "Загружает локальный файл в draft-зону задания Moodle (repository_ajax.php action=upload) " +
			"и отправляет форму savesubmission; при необходимости нажимает финальную кнопку отправки. " +
			"Меняет Moodle: нужен MOODLE_MCP_ALLOW_WRITES=1 и confirm=true, автоматически не вызывается. " +
			"Файл только локальный, внутри MOODLE_MCP_UPLOAD_DIR (по умолчанию StateDir/files), не больше 25 МБ и лимита задания.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, IdempotentHint: false},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in AssignSubmitInput) (*mcp.CallToolResult, AssignSubmitOutput, error) {
		out, err := submitAssignment(ctx, sess, in)
		if err != nil {
			return nil, AssignSubmitOutput{}, err
		}
		return nil, out, nil
	})
}

// submitAssignment проверяет запись, читает локальный файл и отправляет его в Moodle.
func submitAssignment(ctx context.Context, sess *Session, in AssignSubmitInput) (AssignSubmitOutput, error) {
	if in.CMID <= 0 {
		return AssignSubmitOutput{}, toolFailure("bad_input", "укажите cmid задания из структуры курса", nil)
	}
	rawPath := strings.TrimSpace(in.FilePath)
	if rawPath == "" {
		return AssignSubmitOutput{}, toolFailure("bad_input", "укажите file_path локального файла", nil)
	}
	if err := requireWrite(sess, in.Confirm); err != nil {
		return AssignSubmitOutput{}, err
	}
	name, data, err := readAssignmentUpload(sess.cfg, rawPath)
	if err != nil {
		return AssignSubmitOutput{}, err
	}
	started := time.Now()
	logx.Infof("mcpapp", "задание cmid=%d: submit файла %q (%d байт)", in.CMID, name, len(data))

	var res moodle.AssignmentSubmitResult
	err = sess.WithClient(ctx, func(ctx context.Context, c *moodle.Client) error {
		var serr error
		res, serr = c.SubmitAssignment(ctx, in.CMID, name, data)
		return serr
	})
	if err != nil {
		logx.Warnf("mcpapp", "задание cmid=%d: submit не прошёл за %s: %v",
			in.CMID, time.Since(started).Round(time.Millisecond), err)
		return AssignSubmitOutput{}, assignToolError(err)
	}
	out := AssignSubmitOutput{
		CMID:      res.CMID,
		FileName:  res.FileName,
		Size:      res.Size,
		Status:    res.Status,
		Submitted: res.Submitted,
	}
	logx.Infof("mcpapp", "задание cmid=%d: submit файла %q, статус=%s, submitted=%t, %s",
		in.CMID, res.FileName, res.Status, res.Submitted, time.Since(started).Round(time.Millisecond))
	return out, nil
}

// readAssignmentUpload читает локальный файл только из разрешённого каталога
// (MOODLE_MCP_UPLOAD_DIR, по умолчанию StateDir/files) через os.Root: symlink и
// .. за пределы корня отклоняются, файл открывается один раз и читается с
// потолком 25 МБ, чтобы между stat и чтением нельзя было подменить размер.
func readAssignmentUpload(cfg Config, rawPath string) (string, []byte, error) {
	rootDir := strings.TrimSpace(cfg.UploadDir)
	if rootDir == "" {
		rootDir = filepath.Join(cfg.StateDir, "files")
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return "", nil, toolFailure("bad_input", "не удалось определить каталог загрузок MOODLE_MCP_UPLOAD_DIR", err)
	}
	root, err := os.OpenRoot(absRoot)
	if err != nil {
		return "", nil, toolFailure("bad_input", "каталог загрузок MOODLE_MCP_UPLOAD_DIR недоступен", err)
	}
	defer func() { _ = root.Close() }()

	target := rawPath
	if !filepath.IsAbs(target) {
		target = filepath.Join(absRoot, target)
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", nil, toolFailure("bad_input", "некорректный file_path", err)
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", nil, toolFailure("bad_input", "file_path должен быть внутри MOODLE_MCP_UPLOAD_DIR", nil)
	}
	f, err := root.Open(rel)
	if err != nil {
		return "", nil, toolFailure("bad_input", "файл не найден или выходит за пределы MOODLE_MCP_UPLOAD_DIR", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", nil, toolFailure("bad_input", "не удалось получить размер файла", err)
	}
	if !info.Mode().IsRegular() {
		return "", nil, toolFailure("bad_input", "file_path должен быть обычным файлом", nil)
	}
	if info.Size() <= 0 {
		return "", nil, toolFailure("bad_input", "файл пустой", nil)
	}
	limit := int64(moodle.AssignmentUploadLimitDefault)
	if info.Size() > limit {
		return "", nil, assignToolError(fmt.Errorf("%w: %d > %d",
			moodle.ErrAssignmentFileTooLarge, info.Size(), limit))
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return "", nil, toolFailure("bad_input", "не удалось прочитать файл", err)
	}
	if int64(len(data)) > limit {
		return "", nil, assignToolError(fmt.Errorf("%w: больше %d байт",
			moodle.ErrAssignmentFileTooLarge, limit))
	}
	if len(data) == 0 {
		return "", nil, toolFailure("bad_input", "файл пустой", nil)
	}
	return filepath.Base(rel), data, nil
}

// assignToolError добавляет к ошибке код и действие для LLM.
func assignToolError(err error) error {
	code := "moodle_error"
	switch {
	case errors.Is(err, ErrWritesDisabled):
		code = "writes_disabled"
	case errors.Is(err, ErrConfirmationRequired):
		code = "confirmation_required"
	case errors.Is(err, moodle.ErrAssignmentBadInput):
		code = "bad_input"
	case errors.Is(err, moodle.ErrAssignmentForm):
		code = "assignment_unavailable"
	case errors.Is(err, moodle.ErrAssignmentUnsupported):
		code = "unsupported_assignment"
	case errors.Is(err, moodle.ErrAssignmentFileTooLarge):
		code = "too_large"
	case errors.Is(err, moodle.ErrAssignmentUpload):
		code = "upload_rejected"
	case errors.Is(err, ErrNoCredentials):
		code = "auth_required"
	case errors.Is(err, moodle.ErrUnauthorized):
		code = "auth_expired"
	case errors.Is(err, context.DeadlineExceeded):
		code = "timeout"
	}
	return toolFailure(code, "проверьте cmid, file_path и сессию (moodle_status)", err)
}
