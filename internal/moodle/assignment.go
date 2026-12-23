package moodle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/r4r1ty-tech/AIstudydevb2bsaas/internal/logx"
	"github.com/r4r1ty-tech/AIstudydevb2bsaas/internal/model"
)

const (
	// AssignmentUploadLimitDefault — потолок файла для сдачи задания (25 МБ).
	AssignmentUploadLimitDefault = 25 << 20
	assignEditAccept             = "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"
)

var (
	// ErrAssignmentBadInput — некорректные cmid, имя файла или пустой файл.
	ErrAssignmentBadInput = errors.New("moodle: assign: некорректные аргументы")
	// ErrAssignmentForm — на странице задания нет формы сдачи.
	ErrAssignmentForm = errors.New("moodle: assign: форма сдачи не найдена")
	// ErrAssignmentFileTooLarge — файл больше лимита Moodle или 25 МБ.
	ErrAssignmentFileTooLarge = errors.New("moodle: assign: файл больше лимита")
	// ErrAssignmentUpload — Moodle отклонил загрузку в draft-зону.
	ErrAssignmentUpload = errors.New("moodle: assign: загрузка файла отклонена")
	// ErrAssignmentUnsupported — задание с онлайн-текстом или групповое: такой
	// сценарий сдачи файлом не поддерживается.
	ErrAssignmentUnsupported = errors.New("moodle: assign: тип задания не поддерживается")
)

var fileManagerInitRe = regexp.MustCompile(`M\.form_filemanager\.init\(Y,\s*`)

// AssignmentSubmitResult — результат загрузки файла и отправки задания.
type AssignmentSubmitResult struct {
	CMID      int64
	FileName  string
	Size      int64
	Status    string // статус страницы Moodle: submitted/draft/todo/done
	Submitted bool
}

type assignmentForm struct {
	values       url.Values
	submitName   string
	submitValue  string
	itemID       int64
	clientID     string
	ctxID        int64
	author       string
	maxBytes     int64
	uploadRepoID string
	sesskey      string
}

type assignmentFileManager struct {
	itemID   int64
	clientID string
	ctxID    int64
	author   string
	maxBytes int64
	maxFiles int
}

// SubmitAssignment загружает файл в draft-зону задания Moodle и отправляет
// форму savesubmission. При необходимости после сохранения нажимает финальную
// кнопку «Отправить» (форма с action=submit). Меняет Moodle: вызывающий слой
// обязан проверить MOODLE_MCP_ALLOW_WRITES=1 и confirm=true.
func (c *Client) SubmitAssignment(ctx context.Context, cmid int64, fileName string, data []byte) (AssignmentSubmitResult, error) {
	if cmid <= 0 {
		return AssignmentSubmitResult{}, fmt.Errorf("%w: cmid=%d", ErrAssignmentBadInput, cmid)
	}
	name := sanitizeFilename(fileName)
	if name == "" {
		return AssignmentSubmitResult{}, fmt.Errorf("%w: пустое имя файла", ErrAssignmentBadInput)
	}
	if len(data) == 0 {
		return AssignmentSubmitResult{}, fmt.Errorf("%w: пустой файл", ErrAssignmentBadInput)
	}
	started := time.Now()
	logx.Debugf("moodle", "задание cmid=%d: сдача файла %q, %d байт", cmid, name, len(data))

	form, err := c.fetchAssignmentForm(ctx, cmid)
	if err != nil {
		logx.Warnf("moodle", "задание cmid=%d: форма сдачи недоступна: %v", cmid, err)
		return AssignmentSubmitResult{}, err
	}
	if int64(len(data)) > form.maxBytes {
		logx.Warnf("moodle", "задание cmid=%d: файл %q %d байт больше лимита %d", cmid, name, len(data), form.maxBytes)
		return AssignmentSubmitResult{}, fmt.Errorf("%w: %d > %d", ErrAssignmentFileTooLarge, len(data), form.maxBytes)
	}
	if err := c.uploadAssignmentDraft(ctx, cmid, form, name, data); err != nil {
		return AssignmentSubmitResult{}, err
	}

	vals := cloneFormValues(form.values)
	vals.Set("files_filemanager", strconv.FormatInt(form.itemID, 10))
	if form.submitName != "" {
		vals.Set(form.submitName, form.submitValue)
	}
	if vals.Get("sesskey") == "" {
		vals.Set("sesskey", form.sesskey)
	}
	doc, _, err := c.PostForm(ctx, fmt.Sprintf("/mod/assign/view.php?id=%d", cmid), vals)
	if err != nil {
		logx.Warnf("moodle", "задание cmid=%d: savesubmission не прошёл: %v", cmid, err)
		return AssignmentSubmitResult{}, fmt.Errorf("moodle: assign submit cmid=%d: %w", cmid, err)
	}
	status := assignStatus(doc)
	if status == model.MoodleDraft {
		finalDoc, ferr := c.submitAssignmentFinal(ctx, cmid, doc, form.sesskey)
		if ferr != nil {
			logx.Warnf("moodle", "задание cmid=%d: финальная отправка не прошла: %v", cmid, ferr)
			return AssignmentSubmitResult{}, ferr
		}
		status = assignStatus(finalDoc)
	}

	out := AssignmentSubmitResult{
		CMID:      cmid,
		FileName:  name,
		Size:      int64(len(data)),
		Status:    status,
		Submitted: status == model.MoodleSubmitted,
	}
	if out.Submitted {
		logx.Infof("moodle", "задание cmid=%d: файл %q (%d байт) сдан, статус=%s, %s",
			cmid, name, len(data), status, time.Since(started).Round(time.Millisecond))
	} else {
		logx.Warnf("moodle", "задание cmid=%d: файл %q загружен, но статус=%s (не отправлено на оценивание), %s",
			cmid, name, status, time.Since(started).Round(time.Millisecond))
	}
	return out, nil
}

// fetchAssignmentForm открывает форму editsubmission и разбирает скрытые поля,
// draft itemid, лимит размера и параметры filemanager для загрузки.
func (c *Client) fetchAssignmentForm(ctx context.Context, cmid int64) (assignmentForm, error) {
	path := fmt.Sprintf("/mod/assign/view.php?id=%d&action=editsubmission", cmid)
	resp, body, err := c.s.Get(ctx, path, assignEditAccept) //nolint:bodyclose // тело читает и закрывает websess.Session.Do
	if err != nil {
		return assignmentForm{}, fmt.Errorf("moodle: assign edit cmid=%d: %w", cmid, err)
	}
	if onLoginPage(resp) {
		c.setSesskey("")
		return assignmentForm{}, ErrUnauthorized
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusBadRequest {
		return assignmentForm{}, fmt.Errorf("moodle: assign edit cmid=%d: status %d", cmid, resp.StatusCode)
	}
	if key := findSesskey(body); key != "" {
		c.setSesskey(key)
	}
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return assignmentForm{}, fmt.Errorf("moodle: assign edit cmid=%d: parse: %w", cmid, err)
	}
	formSel := doc.Find("form").FilterFunction(func(_ int, s *goquery.Selection) bool {
		return s.Find("input[name=action]").FilterFunction(func(_ int, a *goquery.Selection) bool {
			return a.AttrOr("value", "") == "savesubmission"
		}).Length() > 0
	}).First()
	if formSel.Length() == 0 {
		return assignmentForm{}, fmt.Errorf("%w: cmid=%d (нет доступа к сдаче или форма недоступна)", ErrAssignmentForm, cmid)
	}
	if reason := unsupportedAssignmentReason(formSel); reason != "" {
		return assignmentForm{}, fmt.Errorf("%w: %s", ErrAssignmentUnsupported, reason)
	}
	vals, submitName, submitValue := collectAssignmentForm(formSel)
	fm, err := parseAssignmentFileManager(body)
	if err != nil {
		return assignmentForm{}, fmt.Errorf("%w: %v", ErrAssignmentForm, err)
	}
	itemID := fm.itemID
	if raw := strings.TrimSpace(vals.Get("files_filemanager")); raw != "" {
		id, perr := strconv.ParseInt(raw, 10, 64)
		if perr != nil || id <= 0 {
			return assignmentForm{}, fmt.Errorf("%w: некорректный files_filemanager=%q", ErrAssignmentForm, raw)
		}
		itemID = id
	}
	if itemID <= 0 || fm.clientID == "" || fm.ctxID <= 0 {
		return assignmentForm{}, fmt.Errorf("%w: неполные параметры filemanager (itemid=%d, client_id=%q, ctx=%d)",
			ErrAssignmentForm, itemID, fm.clientID, fm.ctxID)
	}
	uploadRepoID := findUploadRepoID(body)
	if uploadRepoID == "" {
		return assignmentForm{}, fmt.Errorf("%w: на странице нет хранилища type=upload", ErrAssignmentForm)
	}
	maxBytes := fm.maxBytes
	if maxBytes <= 0 || maxBytes > AssignmentUploadLimitDefault {
		maxBytes = AssignmentUploadLimitDefault
	}
	sesskey := strings.TrimSpace(vals.Get("sesskey"))
	if sesskey == "" {
		sesskey, err = c.key(ctx)
		if err != nil {
			return assignmentForm{}, err
		}
	}
	logx.Debugf("moodle", "задание cmid=%d: форма сдачи, itemid=%d, ctx=%d, maxbytes=%d, maxfiles=%d",
		cmid, itemID, fm.ctxID, maxBytes, fm.maxFiles)
	return assignmentForm{
		values:       vals,
		submitName:   submitName,
		submitValue:  submitValue,
		itemID:       itemID,
		clientID:     fm.clientID,
		ctxID:        fm.ctxID,
		author:       fm.author,
		maxBytes:     maxBytes,
		uploadRepoID: uploadRepoID,
		sesskey:      sesskey,
	}, nil
}

// uploadAssignmentDraft загружает файл в draft-зону Moodle через
// repository_ajax.php?action=upload и проверяет JSON-ответ.
func (c *Client) uploadAssignmentDraft(ctx context.Context, cmid int64, form assignmentForm, name string, data []byte) error {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fields := []FormField{
		{Name: "repo_id", Value: form.uploadRepoID},
		{Name: "p", Value: ""},
		{Name: "page", Value: ""},
		{Name: "env", Value: "filemanager"},
		{Name: "sesskey", Value: form.sesskey},
		{Name: "maxbytes", Value: strconv.FormatInt(form.maxBytes, 10)},
		{Name: "areamaxbytes", Value: "-1"},
		{Name: "ctx_id", Value: strconv.FormatInt(form.ctxID, 10)},
		{Name: "client_id", Value: form.clientID},
		{Name: "itemid", Value: strconv.FormatInt(form.itemID, 10)},
		{Name: "savepath", Value: "/"},
		{Name: "title", Value: name},
		{Name: "author", Value: form.author},
		{Name: "license", Value: ""},
	}
	for _, f := range fields {
		if err := mw.WriteField(f.Name, f.Value); err != nil {
			return fmt.Errorf("moodle: assign upload cmid=%d: поле %s: %w", cmid, f.Name, err)
		}
	}
	part, err := mw.CreateFormFile("repo_upload_file", name)
	if err != nil {
		return fmt.Errorf("moodle: assign upload cmid=%d: файл: %w", cmid, err)
	}
	if _, err := part.Write(data); err != nil {
		return fmt.Errorf("moodle: assign upload cmid=%d: запись файла: %w", cmid, err)
	}
	if err := mw.Close(); err != nil {
		return fmt.Errorf("moodle: assign upload cmid=%d: close multipart: %w", cmid, err)
	}

	req, err := c.s.Request(ctx, http.MethodPost, "/repository/repository_ajax.php?action=upload", &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Referer", c.s.URL(fmt.Sprintf("/mod/assign/view.php?id=%d&action=editsubmission", cmid)))
	resp, respBody, err := c.s.Do(req) //nolint:bodyclose // тело читает и закрывает websess.Session.Do
	if err != nil {
		logx.Warnf("moodle", "задание cmid=%d: upload запрос: %v", cmid, err)
		return fmt.Errorf("moodle: assign upload cmid=%d: %w", cmid, err)
	}
	if onLoginPage(resp) {
		c.setSesskey("")
		return ErrUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("moodle: assign upload cmid=%d: status %d", cmid, resp.StatusCode)
	}
	var up struct {
		File  string `json:"file"`
		Event string `json:"event"`
		Error string `json:"error"`
		ID    int64  `json:"id"`
	}
	if err := json.Unmarshal(respBody, &up); err != nil {
		logx.Warnf("moodle", "задание cmid=%d: upload ответ не JSON (%d байт): %v", cmid, len(respBody), err)
		return fmt.Errorf("moodle: assign upload cmid=%d: decode: %w", cmid, err)
	}
	if up.Error != "" {
		logx.Warnf("moodle", "задание cmid=%d: upload отклонён: %s", cmid, clipAssignError(up.Error))
		return fmt.Errorf("%w: %s", ErrAssignmentUpload, clipAssignError(up.Error))
	}
	if up.Event == "fileexists" {
		// Повтор после оборванного savesubmission: файл уже лежит в этой draft-зоне.
		logx.Debugf("moodle", "задание cmid=%d: файл %q уже есть в draft itemid=%d", cmid, name, form.itemID)
		return nil
	}
	if strings.TrimSpace(up.File) == "" {
		return fmt.Errorf("%w: Moodle вернул пустое имя файла", ErrAssignmentUpload)
	}
	logx.Debugf("moodle", "задание cmid=%d: файл %q загружен в draft itemid=%d, %d байт", cmid, up.File, up.ID, len(data))
	return nil
}

// submitAssignmentFinal нажимает кнопку финальной отправки, если Moodle после
// savesubmission оставил ответ черновиком и показал форму с action=submit.
func (c *Client) submitAssignmentFinal(ctx context.Context, cmid int64, doc *goquery.Document, sesskey string) (*goquery.Document, error) {
	formSel := doc.Find("form").FilterFunction(func(_ int, s *goquery.Selection) bool {
		return s.Find("input[name=action]").FilterFunction(func(_ int, a *goquery.Selection) bool {
			return a.AttrOr("value", "") == "submit"
		}).Length() > 0
	}).First()
	if formSel.Length() == 0 {
		return doc, nil
	}
	vals, submitName, submitValue := collectAssignmentForm(formSel)
	if vals.Get("action") == "" {
		vals.Set("action", "submit")
	}
	if rawID := strings.TrimSpace(vals.Get("id")); rawID != "" {
		id, err := strconv.ParseInt(rawID, 10, 64)
		if err != nil || id != cmid {
			logx.Warnf("moodle", "задание cmid=%d: форма submit относится к другому id=%q — пропущена", cmid, rawID)
			return doc, nil
		}
	} else {
		vals.Set("id", strconv.FormatInt(cmid, 10))
	}
	if vals.Get("sesskey") == "" {
		vals.Set("sesskey", sesskey)
	}
	if submitName != "" {
		vals.Set(submitName, submitValue)
	}
	finalDoc, _, err := c.PostForm(ctx, fmt.Sprintf("/mod/assign/view.php?id=%d", cmid), vals)
	if err != nil {
		return nil, fmt.Errorf("moodle: assign final submit cmid=%d: %w", cmid, err)
	}
	return finalDoc, nil
}

// collectAssignmentForm собирает поля формы, пропуская файлы, непроверенные
// checkbox/radio и кнопки сброса; первая submit-кнопка возвращается отдельно.
func collectAssignmentForm(form *goquery.Selection) (url.Values, string, string) {
	vals := url.Values{}
	var submitName, submitValue string
	form.Find("input[name], button[name], select[name], textarea[name]").Each(func(_ int, field *goquery.Selection) {
		name := field.AttrOr("name", "")
		if name == "" {
			return
		}
		if _, disabled := field.Attr("disabled"); disabled {
			return
		}
		typ := strings.ToLower(field.AttrOr("type", ""))
		if typ == "submit" || (field.Is("button") && (typ == "" || typ == "submit")) {
			if submitName == "" && name != "cancel" {
				submitName = name
				submitValue = field.AttrOr("value", strings.TrimSpace(field.Text()))
			}
			return
		}
		if typ == "button" || typ == "file" || typ == "reset" || typ == "image" {
			return
		}
		if typ == "checkbox" || typ == "radio" {
			if _, checked := field.Attr("checked"); !checked {
				return
			}
		}
		vals.Set(name, fieldValue(field))
	})
	return vals, submitName, submitValue
}

// fieldValue берёт значение поля формы: value, выбранную опцию или текст.
func fieldValue(field *goquery.Selection) string {
	if field.Is("select") {
		opt := field.Find("option[selected]").First()
		if opt.Length() == 0 {
			opt = field.Find("option").First()
		}
		return opt.AttrOr("value", strings.TrimSpace(opt.Text()))
	}
	if field.Is("textarea") {
		return field.Text()
	}
	return field.AttrOr("value", "")
}

// cloneFormValues копирует url.Values, чтобы не менять исходные поля формы.
func cloneFormValues(in url.Values) url.Values {
	out := make(url.Values, len(in))
	for k, vs := range in {
		out[k] = append([]string(nil), vs...)
	}
	return out
}

// unsupportedAssignmentReason отклоняет задания с онлайн-текстом или выбором
// группы: инструмент умеет только загрузку файла.
func unsupportedAssignmentReason(form *goquery.Selection) string {
	if form.Find("textarea[name*='onlinetext'], input[name*='onlinetext'], select[name*='onlinetext']").Length() > 0 {
		return "онлайн-текст"
	}
	if form.Find("select[name='groupid'], input[name='groupid']").Length() > 0 {
		return "групповое задание"
	}
	return ""
}

// findUploadRepoID разбирает карту repositories из JS-конфига filepicker и
// возвращает id репозитория type=upload независимо от порядка ключей.
func findUploadRepoID(page []byte) string {
	const marker = `"repositories":`
	idx := bytes.Index(page, []byte(marker))
	if idx < 0 {
		return ""
	}
	rest := bytes.TrimLeft(page[idx+len(marker):], " \t\r\n")
	dec := json.NewDecoder(bytes.NewReader(rest))
	var repos map[string]struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := dec.Decode(&repos); err != nil {
		return ""
	}
	for _, repo := range repos {
		if repo.Type == "upload" && repo.ID != "" {
			return repo.ID
		}
	}
	return ""
}

// clipAssignError ограничивает текст ошибки Moodle в логе и ответе.
func clipAssignError(s string) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > 200 {
		return string(r[:200]) + "…"
	}
	return string(r)
}

// parseAssignmentFileManager вытаскивает JSON из M.form_filemanager.init(Y, ...).
func parseAssignmentFileManager(page []byte) (assignmentFileManager, error) {
	loc := fileManagerInitRe.FindIndex(page)
	if len(loc) != 2 {
		return assignmentFileManager{}, errors.New("не найден M.form_filemanager.init")
	}
	dec := json.NewDecoder(bytes.NewReader(page[loc[1]:]))
	dec.UseNumber()
	var raw map[string]any
	if err := dec.Decode(&raw); err != nil {
		return assignmentFileManager{}, fmt.Errorf("разобрать filemanager: %w", err)
	}
	fm := assignmentFileManager{
		itemID:   intFromJSON(raw["itemid"]),
		clientID: stringFromJSON(raw["client_id"]),
		author:   stringFromJSON(raw["author"]),
		maxBytes: intFromJSON(raw["maxbytes"]),
		maxFiles: int(intFromJSON(raw["maxfiles"])),
	}
	if ctxAny, ok := raw["context"].(map[string]any); ok {
		fm.ctxID = intFromJSON(ctxAny["id"])
	}
	if fm.ctxID <= 0 {
		fm.ctxID = intFromJSON(raw["ctx_id"])
	}
	if fm.itemID <= 0 {
		fm.itemID = intFromJSON(raw["draftitemid"])
	}
	return fm, nil
}

// intFromJSON приводит число или строку из JSON-конфига Moodle к int64.
func intFromJSON(v any) int64 {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		if f, err := x.Float64(); err == nil {
			return int64(f)
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
			return n
		}
	}
	return 0
}

// stringFromJSON возвращает строку из JSON-значения или пустую строку.
func stringFromJSON(v any) string {
	s, _ := v.(string)
	return s
}
