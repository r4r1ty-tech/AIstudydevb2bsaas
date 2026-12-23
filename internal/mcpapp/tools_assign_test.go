package mcpapp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/r4r1ty-tech/AIstudydevb2bsaas/internal/moodle"
)

const assignEditFixture = `<html><body>
<form method="post" action="/moodle/mod/assign/view.php" id="mform1">
  <input type="hidden" name="lastmodified" value="1700000000">
  <input type="hidden" name="id" value="990015">
  <input type="hidden" name="userid" value="700001">
  <input type="hidden" name="action" value="savesubmission">
  <input type="hidden" name="sesskey" value="SESSKEY123">
  <input type="hidden" name="_qf__mod_assign_submission_form" value="1">
  <input type="hidden" name="mform_isexpanded_id_submissionheader" value="1">
  <input value="515151" name="files_filemanager" type="hidden" id="id_files_filemanager">
  <input type="submit" name="submitbutton" value="Сохранить">
</form>
<script>
M.form_filemanager.init(Y, {"path":[{"name":"Файлы","path":"\/"}],"itemid":515151,"list":[],"filecount":0,"mainfile":"","maxbytes":"5242880","maxfiles":"1","client_id":"client-xyz","subdirs":1,"target":"id_files_filemanager","accepted_types":["*"],"return_types":10,"context":{"id":990001,"contextlevel":70,"instanceid":"990015","path":"\/1\/2\/3\/4\/990001","depth":"5","locked":false},"areamaxbytes":-1,"author":"Иванов Иван"});
Y.use('core_filepicker', function(Y) { M.core_filepicker.set_templates(Y, {"repositories":{"3":{"id":"3","name":"Недавно использованные файлы","type":"recent"},"4":{"id":"4","name":"Загрузить файл","type":"upload"},"5":{"id":"5","name":"По URL","type":"url"}}}); });
</script>
</body></html>`

const assignSubmittedFixture = `<html><body>
<div class="submissionstatustable"><table class="generaltable"><tbody>
<tr><th>Состояние ответа на задание</th><td class="submissionstatussubmitted cell c1">Отправлено для оценивания</td></tr>
</tbody></table></div></body></html>`

type assignCounters struct {
	mu       sync.Mutex
	uploads  int
	saves    int
	fileName string
	content  []byte
	savelD   map[string][]string
}

func newAssignServer(t *testing.T) (*httptest.Server, *assignCounters) {
	t.Helper()
	fake := newFakeMoodle()
	fallback := fake.handler()
	counters := &assignCounters{}
	var srv *httptest.Server
	root := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/moodle/mod/assign/") &&
			r.URL.Path != "/moodle/repository/repository_ajax.php" {
			fallback.ServeHTTP(w, r)
			return
		}
		if !fake.authRequired(w, r) {
			return
		}
		switch {
		case r.URL.Path == "/moodle/mod/assign/view.php" && r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if r.URL.Query().Get("action") == "view" {
				_, _ = w.Write([]byte(assignSubmittedFixture))
				return
			}
			_, _ = w.Write([]byte(assignEditFixture))
		case r.URL.Path == "/moodle/mod/assign/view.php" && r.Method == http.MethodPost:
			if err := r.ParseForm(); err != nil {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			if r.FormValue("action") != "savesubmission" || r.FormValue("sesskey") != testSesskey ||
				r.FormValue("files_filemanager") != "515151" || r.FormValue("id") != "990015" ||
				r.FormValue("submitbutton") != "Сохранить" {
				t.Errorf("savesubmission fields: %v", r.PostForm)
				http.Error(w, "bad savesubmission", http.StatusBadRequest)
				return
			}
			counters.mu.Lock()
			counters.saves++
			counters.savelD = r.PostForm
			counters.mu.Unlock()
			http.Redirect(w, r, srv.URL+"/moodle/mod/assign/view.php?id=990015&action=view", http.StatusSeeOther)
		case r.URL.Path == "/moodle/repository/repository_ajax.php":
			if r.URL.Query().Get("action") != "upload" {
				http.Error(w, "bad upload action", http.StatusBadRequest)
				return
			}
			if err := r.ParseMultipartForm(8 << 20); err != nil {
				http.Error(w, "bad multipart", http.StatusBadRequest)
				return
			}
			for k, want := range map[string]string{
				"repo_id": "4", "env": "filemanager", "sesskey": testSesskey,
				"maxbytes": "5242880", "ctx_id": "990001", "client_id": "client-xyz",
				"itemid": "515151", "savepath": "/",
			} {
				if got := r.FormValue(k); got != want {
					t.Errorf("upload %s = %q, want %q", k, got, want)
				}
			}
			file, hdr, err := r.FormFile("repo_upload_file")
			if err != nil {
				http.Error(w, "no file", http.StatusBadRequest)
				return
			}
			defer func() { _ = file.Close() }()
			data, _ := io.ReadAll(file)
			counters.mu.Lock()
			counters.uploads++
			counters.fileName = hdr.Filename
			counters.content = data
			counters.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"url": "https://do.ssau.ru/moodle/draftfile.php/1/user/draft/515151/" + hdr.Filename,
				"id":  515151, "file": hdr.Filename,
			})
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	})
	srv = httptest.NewServer(root)
	t.Cleanup(srv.Close)
	return srv, counters
}

func uploadDirOf(sess *Session) string {
	if dir := strings.TrimSpace(sess.cfg.UploadDir); dir != "" {
		return dir
	}
	return filepath.Join(sess.cfg.StateDir, "files")
}

func writeTestFile(t *testing.T, sess *Session, name, content string) string {
	t.Helper()
	dir := uploadDirOf(sess)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAssignSubmitToolDisabledAndConfirm(t *testing.T) {
	srv, counters := newAssignServer(t)

	// Запись выключена по умолчанию.
	sess := newQuizSession(t, srv.URL, false)
	file := writeTestFile(t, sess, "lab_test.ipynb", "{}")
	cs, ctx := connectMCP(t, sess)
	msg := callToolError(t, cs, ctx, "moodle_assign_submit", map[string]any{
		"cmid": 990015, "file_path": file, "confirm": true,
	})
	if !strings.Contains(msg, "writes_disabled") {
		t.Fatalf("ошибка: %s", msg)
	}

	// Включённая запись без confirm=true — подтверждение обязательно.
	sess = newQuizSession(t, srv.URL, true)
	file = writeTestFile(t, sess, "lab_test.ipynb", "{}")
	cs, ctx = connectMCP(t, sess)
	msg = callToolError(t, cs, ctx, "moodle_assign_submit", map[string]any{
		"cmid": 990015, "file_path": file,
	})
	if !strings.Contains(msg, "confirmation_required") {
		t.Fatalf("ошибка: %s", msg)
	}
	counters.mu.Lock()
	defer counters.mu.Unlock()
	if counters.uploads != 0 || counters.saves != 0 {
		t.Fatalf("были запросы: uploads=%d saves=%d", counters.uploads, counters.saves)
	}
}

func TestAssignSubmitToolSuccess(t *testing.T) {
	srv, counters := newAssignServer(t)
	sess := newQuizSession(t, srv.URL, true)
	file := writeTestFile(t, sess, "lab_test.ipynb", "notebook-content")
	cs, ctx := connectMCP(t, sess)

	var out AssignSubmitOutput
	callMaterialTool(t, cs, ctx, "moodle_assign_submit", map[string]any{
		"cmid": 990015, "file_path": file, "confirm": true,
	}, &out)
	if out.CMID != 990015 || out.FileName != "lab_test.ipynb" || out.Size != int64(len("notebook-content")) ||
		out.Status != "submitted" || !out.Submitted {
		t.Fatalf("ответ: %+v", out)
	}
	counters.mu.Lock()
	defer counters.mu.Unlock()
	if counters.uploads != 1 || counters.saves != 1 || counters.fileName != "lab_test.ipynb" ||
		string(counters.content) != "notebook-content" {
		t.Fatalf("запросы: uploads=%d saves=%d file=%q data=%q",
			counters.uploads, counters.saves, counters.fileName, counters.content)
	}
}

func TestAssignSubmitToolBadInputAndAnnotations(t *testing.T) {
	srv, _ := newAssignServer(t)
	sess := newQuizSession(t, srv.URL, true)
	cs, ctx := connectMCP(t, sess)

	msg := callToolError(t, cs, ctx, "moodle_assign_submit", map[string]any{
		"cmid": 0, "file_path": "/tmp/x", "confirm": true,
	})
	if !strings.Contains(msg, "bad_input") {
		t.Fatalf("cmid=0: %s", msg)
	}
	msg = callToolError(t, cs, ctx, "moodle_assign_submit", map[string]any{
		"cmid": 990015, "file_path": filepath.Join(uploadDirOf(sess), "missing.ipynb"), "confirm": true,
	})
	if !strings.Contains(msg, "bad_input") {
		t.Fatalf("нет файла: %s", msg)
	}
	outside := filepath.Join(t.TempDir(), "outside.ipynb")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	msg = callToolError(t, cs, ctx, "moodle_assign_submit", map[string]any{
		"cmid": 990015, "file_path": outside, "confirm": true,
	})
	if !strings.Contains(msg, "bad_input") || !strings.Contains(msg, "MOODLE_MCP_UPLOAD_DIR") {
		t.Fatalf("файл вне upload dir: %s", msg)
	}
	uploadDir := uploadDirOf(sess)
	if err := os.MkdirAll(uploadDir, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(uploadDir, "link.ipynb")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	msg = callToolError(t, cs, ctx, "moodle_assign_submit", map[string]any{
		"cmid": 990015, "file_path": link, "confirm": true,
	})
	if !strings.Contains(msg, "bad_input") {
		t.Fatalf("symlink за пределы upload dir: %s", msg)
	}
	empty := writeTestFile(t, sess, "empty.ipynb", "")
	msg = callToolError(t, cs, ctx, "moodle_assign_submit", map[string]any{
		"cmid": 990015, "file_path": empty, "confirm": true,
	})
	if !strings.Contains(msg, "bad_input") {
		t.Fatalf("пустой файл: %s", msg)
	}
	for err, want := range map[error]string{
		moodle.ErrAssignmentForm:         "assignment_unavailable",
		moodle.ErrAssignmentUnsupported:  "unsupported_assignment",
		moodle.ErrAssignmentFileTooLarge: "too_large",
		moodle.ErrAssignmentUpload:       "upload_rejected",
		moodle.ErrUnauthorized:           "auth_expired",
	} {
		if got := assignToolError(err).Error(); !strings.Contains(got, want) {
			t.Errorf("код для %v = %q, want %s", err, got, want)
		}
	}

	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tool := range list.Tools {
		if tool.Name != "moodle_assign_submit" {
			continue
		}
		found = true
		if tool.Annotations == nil || tool.Annotations.ReadOnlyHint {
			t.Fatalf("аннотации %+v", tool.Annotations)
		}
		if tool.Description == "" || !strings.Contains(tool.Description, "confirm=true") {
			t.Fatalf("описание: %q", tool.Description)
		}
	}
	if !found {
		t.Fatal("в tools/list нет moodle_assign_submit")
	}
}
