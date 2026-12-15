package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ledongthuc/pdf"
	_ "github.com/lib/pq"
	"github.com/nguyenthenguyen/docx"
)

type Config struct {
	BotToken          string
	AdminID           int64
	GeminiAPIKey      string
	DatabaseURL       string
	SourceChannelURL  string
	Port              string
}

type Question struct {
	ID          int
	SubjectID   int
	Difficulty  string // easy | medium | hard
	Prompt      string
	Options     []string
	CorrectIdx  int
	Hint        string
	Explanation string
}

type Subject struct {
	ID               int
	Name             string
	QuestionsPerExam int
	TotalQuestions   int
	AttemptCount     int
}

type QuizSession struct {
	ID            int64
	UserID        int64
	Username      string
	FullName      string
	SubjectID     int
	SubjectName   string
	Difficulty    string // easy | medium | hard | mixed
	QuestionIDs   []int
	CurrentIndex  int
	Score         int
	AnsweredCount int
	WrongIDs      []int
	Status        string // active | paused | finished
	StartedAt     time.Time
	UpdatedAt     time.Time
	ActiveChatID  int64
	ActivePollID  string
	ActiveMsgID   int
}

type AdminUploadState struct {
	Step         string // waiting_subject_name | waiting_exam_count | waiting_file
	SubjectName  string
	ExamCount    int
}

type UserFlowState struct {
	Action string // waiting_subject_for_level
	SubjectID int
}

type BotApp struct {
	cfg          Config
	db           *sql.DB
	httpClient   *http.Client
	mu           sync.Mutex
	adminStates  map[int64]*AdminUploadState
	userStates   map[int64]*UserFlowState
	pollToSess   map[string]int64
	msgToSess    map[string]int64 // "chatID:msgID" -> sessionID
}

// Telegram API structures
type TGUpdate struct {
	UpdateID      int            `json:"update_id"`
	Message       *TGMessage     `json:"message"`
	CallbackQuery *TGCallback    `json:"callback_query"`
	PollAnswer    *TGPollAnswer  `json:"poll_answer"`
}

type TGUser struct {
	ID        int64  `json:"id"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Username  string `json:"username"`
}

type TGChat struct {
	ID int64 `json:"id"`
}

type TGDocument struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
}

type TGMessage struct {
	MessageID int         `json:"message_id"`
	From      *TGUser     `json:"from"`
	Chat      TGChat      `json:"chat"`
	Text      string      `json:"text"`
	Document  *TGDocument `json:"document"`
}

type TGCallback struct {
	ID      string     `json:"id"`
	From    TGUser     `json:"from"`
	Message *TGMessage `json:"message"`
	Data    string     `json:"data"`
}

type TGPollAnswer struct {
	PollID    string `json:"poll_id"`
	User      TGUser `json:"user"`
	OptionIDs []int  `json:"option_ids"`
}

type InlineButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data,omitempty"`
	URL          string `json:"url,omitempty"`
}

type InlineKeyboardMarkup struct {
	InlineKeyboard [][]InlineButton `json:"inline_keyboard"`
}

type GeneratedQuestion struct {
	Difficulty  string   `json:"difficulty"`
	Question    string   `json:"question"`
	Options     []string `json:"options"`
	CorrectIdx  int      `json:"correct_index"`
	Hint        string   `json:"hint"`
	Explanation string   `json:"explanation"`
}

func loadConfig() Config {
	cfg := Config{
		BotToken:         os.Getenv("BOT_TOKEN"),
		GeminiAPIKey:     os.Getenv("GEMINI_API_KEY"),
		DatabaseURL:      os.Getenv("DATABASE_URL"),
		SourceChannelURL: os.Getenv("SOURCE_CHANNEL_URL"),
		Port:             os.Getenv("PORT"),
	}
	if cfg.Port == "" {
		cfg.Port = "8080"
	}
	if cfg.SourceChannelURL == "" {
		cfg.SourceChannelURL = "https://t.me/telegram"
	}
	adminStr := os.Getenv("ADMIN_ID")
	if adminStr != "" {
		id, err := strconv.ParseInt(adminStr, 10, 64)
		if err == nil {
			cfg.AdminID = id
		}
	}
	return cfg
}

func main() {
	rand.Seed(time.Now().UnixNano())
	cfg := loadConfig()

	if cfg.BotToken == "" || cfg.DatabaseURL == "" || cfg.GeminiAPIKey == "" {
		log.Fatal("Missing required environment variables: BOT_TOKEN, DATABASE_URL, GEMINI_API_KEY")
	}

	db, err := sql.Open("postgres", cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}
	defer db.Close()

	if err := db.Ping(); err != nil {
		log.Fatalf("Database ping failed: %v", err)
	}

	app := &BotApp{
		cfg:         cfg,
		db:          db,
		httpClient:  &http.Client{Timeout: 90 * time.Second},
		adminStates: make(map[int64]*AdminUploadState),
		userStates:  make(map[int64]*UserFlowState),
		pollToSess:  make(map[string]int64),
		msgToSess:   make(map[string]int64),
	}

	if err := app.initSchema(); err != nil {
		log.Fatalf("Schema initialization failed: %v", err)
	}

	// Start HTTP health & keep-alive server for Render
	go app.startHTTPServer()

	// Start Telegram Long Polling loop
	log.Println("Starting University MCQ Bot...")
	app.runPolling()
}

func (a *BotApp) initSchema() error {
	schema := `
	CREATE TABLE IF NOT EXISTS subjects (
		id SERIAL PRIMARY KEY,
		name TEXT UNIQUE NOT NULL,
		questions_per_exam INT NOT NULL DEFAULT 15,
		attempt_count INT NOT NULL DEFAULT 0,
		created_at TIMESTAMP NOT NULL DEFAULT NOW()
	);

	CREATE TABLE IF NOT EXISTS questions (
		id SERIAL PRIMARY KEY,
		subject_id INT NOT NULL REFERENCES subjects(id) ON DELETE CASCADE,
		difficulty TEXT NOT NULL CHECK (difficulty IN ('easy', 'medium', 'hard')),
		prompt TEXT NOT NULL,
		options_json TEXT NOT NULL,
		correct_idx INT NOT NULL,
		hint TEXT NOT NULL,
		explanation TEXT NOT NULL,
		wrong_count INT NOT NULL DEFAULT 0
	);

	CREATE TABLE IF NOT EXISTS sessions (
		id BIGSERIAL PRIMARY KEY,
		user_id BIGINT NOT NULL,
		username TEXT NOT NULL DEFAULT '',
		full_name TEXT NOT NULL DEFAULT '',
		subject_id INT NOT NULL REFERENCES subjects(id) ON DELETE CASCADE,
		subject_name TEXT NOT NULL DEFAULT '',
		difficulty TEXT NOT NULL,
		question_ids_json TEXT NOT NULL,
		current_index INT NOT NULL DEFAULT 0,
		score INT NOT NULL DEFAULT 0,
		answered_count INT NOT NULL DEFAULT 0,
		wrong_ids_json TEXT NOT NULL DEFAULT '[]',
		status TEXT NOT NULL DEFAULT 'active',
		started_at TIMESTAMP NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMP NOT NULL DEFAULT NOW()
	);

	CREATE TABLE IF NOT EXISTS saved_questions (
		id SERIAL PRIMARY KEY,
		user_id BIGINT NOT NULL,
		question_id INT NOT NULL REFERENCES questions(id) ON DELETE CASCADE,
		saved_at TIMESTAMP NOT NULL DEFAULT NOW(),
		UNIQUE(user_id, question_id)
	);
	`
	_, err := a.db.Exec(schema)
	return err
}

func (a *BotApp) startHTTPServer() {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("University MCQ Bot is running."))
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	})

	addr := ":" + a.cfg.Port
	log.Printf("HTTP server listening on %s", addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Printf("HTTP server error: %v", err)
	}
}

func (a *BotApp) runPolling() {
	offset := 0
	for {
		updates, err := a.getUpdates(offset)
		if err != nil {
			log.Printf("getUpdates error: %v", err)
			time.Sleep(3 * time.Second)
			continue
		}

		for _, upd := range updates {
			if upd.UpdateID >= offset {
				offset = upd.UpdateID + 1
			}
			go a.handleUpdate(upd)
		}
	}
}

func (a *BotApp) getUpdates(offset int) ([]TGUpdate, error) {
	url := fmt.Sprintf("https://api.telegram.org/bot%s/getUpdates?offset=%d&timeout=25", a.cfg.BotToken, offset)
	resp, err := a.httpClient.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var result struct {
		OK     bool       `json:"ok"`
		Result []TGUpdate `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	if !result.OK {
		return nil, fmt.Errorf("telegram api returned ok=false")
	}
	return result.Result, nil
}

func (a *BotApp) handleUpdate(upd TGUpdate) {
	switch {
	case upd.Message != nil:
		a.handleMessage(upd.Message)
	case upd.CallbackQuery != nil:
		a.handleCallback(upd.CallbackQuery)
	case upd.PollAnswer != nil:
		a.handlePollAnswer(upd.PollAnswer)
	}
}

func fullNameOf(u *TGUser) string {
	if u == nil {
		return "مستخدم"
	}
	name := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if name == "" {
		if u.Username != "" {
			return "@" + u.Username
		}
		return fmt.Sprintf("User %d", u.ID)
	}
	return name
}

func usernameOf(u *TGUser) string {
	if u == nil || u.Username == "" {
		return "غير متوفر"
	}
	return "@" + u.Username
}

func (a *BotApp) handleMessage(msg *TGMessage) {
	if msg.From == nil {
		return
	}
	userID := msg.From.ID
	chatID := msg.Chat.ID
	text := strings.TrimSpace(msg.Text)

	// Admin commands & upload flow
	if userID == a.cfg.AdminID {
		if text == "/admin" {
			a.sendAdminMenu(chatID)
			return
		}
		if text == "/stats" {
			a.sendAdminStats(chatID)
			return
		}

		a.mu.Lock()
		admState := a.adminStates[userID]
		a.mu.Unlock()

		if admState != nil {
			switch admState.Step {
			case "waiting_subject_name":
				if text == "" {
					a.sendText(chatID, "أرسل اسم المادة بشكل نصي واضح.", nil)
					return
				}
				admState.SubjectName = text
				admState.Step = "waiting_exam_count"
				a.sendText(chatID, fmt.Sprintf("ممتاز! المادة: *%s*\nكم عدد أسئلة الاختبار الواحد الذي يظهر للطالب؟ (مثلاً: 15)", escapeMD(text)), nil)
				return

			case "waiting_exam_count":
				cnt, err := strconv.Atoi(text)
				if err != nil || cnt < 1 || cnt > 100 {
					a.sendText(chatID, "أدخل رقماً صحيحاً بين 1 و 100 لعدد أسئلة الاختبار.", nil)
					return
				}
				admState.ExamCount = cnt
				admState.Step = "waiting_file"
				a.sendText(chatID, fmt.Sprintf("تم تحديد عدد الأسئلة لكل اختبار: *%d*\nالآن أرسل ملف المادة (`PDF`, `DOCX`, أو `TXT`) لتوليد الأسئلة وتقسيمها إلى (سهل، متوسط، صعب).", cnt), nil)
				return

			case "waiting_file":
				if msg.Document == nil {
					a.sendText(chatID, "يرجى إرسال ملف (`PDF`, `DOCX`, أو `TXT`) أو كتابة /cancel للإلغاء.", nil)
					return
				}
				a.mu.Lock()
				delete(a.adminStates, userID)
				a.mu.Unlock()
				a.processUploadedMaterial(chatID, admState.SubjectName, admState.ExamCount, msg.Document)
				return
			}
		}
	}

	if text == "/cancel" {
		a.mu.Lock()
		delete(a.adminStates, userID)
		delete(a.userStates, userID)
		a.mu.Unlock()
		a.sendText(chatID, "تم إلغاء العملية الحالية.", nil)
		a.sendMainMenu(chatID, userID)
		return
	}

	if text == "/start" || text == "القائمة الرئيسية" {
		a.sendMainMenu(chatID, userID)
		return
	}

	a.sendMainMenu(chatID, userID)
}

func (a *BotApp) sendMainMenu(chatID, userID int64) {
	rows := [][]InlineButton{
		{
			{Text: "📚 بدء اختبار جديد", CallbackData: "menu_subjects"},
		},
		{
			{Text: "⏸️ متابعة اختبار متوقف", CallbackData: "menu_resume"},
			{Text: "💾 الأسئلة المحفوظة", CallbackData: "menu_saved"},
		},
		{
			{Text: "↗ قناة السورس", URL: a.cfg.SourceChannelURL},
		},
	}
	if userID == a.cfg.AdminID {
		rows = append(rows, []InlineButton{
			{Text: "🛠️ لوحة المطور", CallbackData: "admin_panel"},
		})
	}
	markup := &InlineKeyboardMarkup{InlineKeyboard: rows}
	a.sendText(chatID, "🎓 *أهلاً بك في بوت الاختبارات الجامعية الذكي*\nاختر مادة وابدأ اختبارك (سهل، متوسط، صعب، أو مختلط) مع تتبع التقدم والنتائج:", markup)
}

func (a *BotApp) sendAdminMenu(chatID int64) {
	markup := &InlineKeyboardMarkup{
		InlineKeyboard: [][]InlineButton{
			{
				{Text: "📥 رفع ملف مادة وتوليد أسئلة", CallbackData: "admin_upload"},
			},
			{
				{Text: "📊 إحصائيات المواد والأسئلة", CallbackData: "admin_stats"},
				{Text: "🗑️ حذف مادة", CallbackData: "admin_delete_list"},
			},
			{
				{Text: "🏠 القائمة الرئيسية", CallbackData: "main_menu"},
			},
		},
	}
	a.sendText(chatID, "🛠️ *لوحة تحكم المطور*\nيمكنك رفع ملفات المواد وتوليد بنوك أسئلة متعددة المستويات، ومراقبة إحصائيات الطلاب ونتائجهم.", markup)
}

func (a *BotApp) handleCallback(cb *TGCallback) {
	if cb.Message == nil {
		return
	}
	userID := cb.From.ID
	chatID := cb.Message.Chat.ID
	data := cb.Data

	// Answer callback immediately so loading spinner stops
	_ = a.answerCallback(cb.ID, "", false)

	switch {
	case data == "main_menu":
		a.sendMainMenu(chatID, userID)

	case data == "admin_panel":
		if userID != a.cfg.AdminID {
			return
		}
		a.sendAdminMenu(chatID)

	case data == "admin_upload":
		if userID != a.cfg.AdminID {
			return
		}
		a.mu.Lock()
		a.adminStates[userID] = &AdminUploadState{Step: "waiting_subject_name"}
		a.mu.Unlock()
		a.sendText(chatID, "أرسل *اسم المادة الجامعية* الآن (مثلاً: التخدير السريري - المرحلة الثالثة):", nil)

	case data == "admin_stats":
		if userID != a.cfg.AdminID {
			return
		}
		a.sendAdminStats(chatID)

	case data == "admin_delete_list":
		if userID != a.cfg.AdminID {
			return
		}
		a.sendDeleteSubjectsMenu(chatID)

	case strings.HasPrefix(data, "admin_del_"):
		if userID != a.cfg.AdminID {
			return
		}
		subID, err := strconv.Atoi(strings.TrimPrefix(data, "admin_del_"))
		if err == nil {
			_, _ = a.db.Exec("DELETE FROM subjects WHERE id = $1", subID)
			a.sendText(chatID, "تم حذف المادة وجميع أسئلتها.", nil)
			a.sendAdminMenu(chatID)
		}

	case data == "menu_subjects":
		a.sendSubjectsMenu(chatID)

	case strings.HasPrefix(data, "sub_"):
		subID, err := strconv.Atoi(strings.TrimPrefix(data, "sub_"))
		if err == nil {
			a.sendDifficultyMenu(chatID, subID)
		}

	case strings.HasPrefix(data, "start_quiz_"):
		// format: start_quiz_<subID>_<difficulty>
		parts := strings.Split(strings.TrimPrefix(data, "start_quiz_"), "_")
		if len(parts) == 2 {
			subID, err := strconv.Atoi(parts[0])
			diff := parts[1]
			if err == nil {
				a.startNewQuiz(chatID, &cb.From, subID, diff)
			}
		}

	case data == "menu_resume":
		a.resumePausedSession(chatID, userID)

	case data == "menu_saved":
		a.sendSavedQuestions(chatID, userID)

	case strings.HasPrefix(data, "saved_q_"):
		qID, err := strconv.Atoi(strings.TrimPrefix(data, "saved_q_"))
		if err == nil {
			a.sendSingleSavedQuestion(chatID, qID)
		}

	case strings.HasPrefix(data, "review_wrong_"):
		sessID, err := strconv.ParseInt(strings.TrimPrefix(data, "review_wrong_"), 10, 64)
		if err == nil {
			a.sendWrongReview(chatID, sessID)
		}

	// Control panel buttons under each Poll
	// format: ctrl_<action>_<sessionID>
	case strings.HasPrefix(data, "ctrl_"):
		parts := strings.Split(data, "_")
		if len(parts) >= 3 {
			action := parts[1]
			sessID, err := strconv.ParseInt(parts[2], 10, 64)
			if err == nil {
				a.handleQuizControl(cb, chatID, sessID, action)
			}
		}
	}
}

func (a *BotApp) sendSubjectsMenu(chatID int64) {
	rows, err := a.db.Query(`
		SELECT s.id, s.name, s.questions_per_exam, COUNT(q.id)
		FROM subjects s
		LEFT JOIN questions q ON q.subject_id = s.id
		GROUP BY s.id, s.name, s.questions_per_exam
		ORDER BY s.name ASC
	`)
	if err != nil {
		a.sendText(chatID, "حدث خطأ أثناء جلب المواد.", nil)
		return
	}
	defer rows.Close()

	var buttons [][]InlineButton
	for rows.Next() {
		var id, perExam, totalQ int
		var name string
		if err := rows.Scan(&id, &name, &perExam, &totalQ); err == nil && totalQ > 0 {
			label := fmt.Sprintf("📘 %s (%d سؤال/اختبار)", name, perExam)
			buttons = append(buttons, []InlineButton{
				{Text: label, CallbackData: fmt.Sprintf("sub_%d", id)},
			})
		}
	}

	if len(buttons) == 0 {
		a.sendText(chatID, "لا توجد مواد جاهزة للاختبار حالياً.", nil)
		return
	}

	buttons = append(buttons, []InlineButton{{Text: "🏠 رجوع", CallbackData: "main_menu"}})
	a.sendText(chatID, "📚 *اختر المادة الجامعية للاختبار:*", &InlineKeyboardMarkup{InlineKeyboard: buttons})
}

func (a *BotApp) sendDifficultyMenu(chatID int64, subjectID int) {
	var name string
	var perExam int
	err := a.db.QueryRow("SELECT name, questions_per_exam FROM subjects WHERE id = $1", subjectID).Scan(&name, &perExam)
	if err != nil {
		a.sendText(chatID, "المادة غير موجودة.", nil)
		return
	}

	markup := &InlineKeyboardMarkup{
		InlineKeyboard: [][]InlineButton{
			{
				{Text: "🟢 سهل", CallbackData: fmt.Sprintf("start_quiz_%d_easy", subjectID)},
				{Text: "🟡 متوسط", CallbackData: fmt.Sprintf("start_quiz_%d_medium", subjectID)},
				{Text: "🔴 صعب", CallbackData: fmt.Sprintf("start_quiz_%d_hard", subjectID)},
			},
			{
				{Text: "⚡ مختلط (متدرج)", CallbackData: fmt.Sprintf("start_quiz_%d_mixed", subjectID)},
			},
			{
				{Text: "↩️ اختيار مادة أخرى", CallbackData: "menu_subjects"},
			},
		},
	}

	text := fmt.Sprintf("🎯 *المادة:* %s\n🔢 *عدد أسئلة الاختبار:* %d\nاختر مستوى الصعوبة للبدء:", escapeMD(name), perExam)
	a.sendText(chatID, text, markup)
}

func (a *BotApp) startNewQuiz(chatID int64, user *TGUser, subjectID int, difficulty string) {
	var subName string
	var perExam int
	err := a.db.QueryRow("SELECT name, questions_per_exam FROM subjects WHERE id = $1", subjectID).Scan(&subName, &perExam)
	if err != nil {
		a.sendText(chatID, "تعذر العثور على المادة.", nil)
		return
	}

	qIDs, err := a.pickQuestionsForQuiz(subjectID, difficulty, perExam)
	if err != nil || len(qIDs) == 0 {
		a.sendText(chatID, "لا تتوفر أسئلة كافية لهذا المستوى في المادة المختارة حالياً.", nil)
		return
	}

	qJSON, _ := json.Marshal(qIDs)
	var sessID int64
	err = a.db.QueryRow(`
		INSERT INTO sessions (user_id, username, full_name, subject_id, subject_name, difficulty, question_ids_json, current_index, score, answered_count, wrong_ids_json, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 0, 0, 0, '[]', 'active')
		RETURNING id
	`, user.ID, usernameOf(user), fullNameOf(user), subjectID, subName, difficulty, string(qJSON)).Scan(&sessID)
	if err != nil {
		a.sendText(chatID, "حدث خطأ أثناء إنشاء جلسة الاختبار.", nil)
		return
	}

	_, _ = a.db.Exec("UPDATE subjects SET attempt_count = attempt_count + 1 WHERE id = $1", subjectID)

	a.sendQuestionPoll(chatID, sessID)
}

func (a *BotApp) pickQuestionsForQuiz(subjectID int, difficulty string, limit int) ([]int, error) {
	var ids []int

	if difficulty == "mixed" {
		easyIDs, _ := a.queryQuestionIDs(subjectID, "easy")
		medIDs, _ := a.queryQuestionIDs(subjectID, "medium")
		hardIDs, _ := a.queryQuestionIDs(subjectID, "hard")

		shuffleInts(easyIDs)
		shuffleInts(medIDs)
		shuffleInts(hardIDs)

		for len(ids) < limit && (len(easyIDs) > 0 || len(medIDs) > 0 || len(hardIDs) > 0) {
			if len(easyIDs) > 0 && len(ids) < limit {
				ids = append(ids, easyIDs[0])
				easyIDs = easyIDs[1:]
			}
			if len(medIDs) > 0 && len(ids) < limit {
				ids = append(ids, medIDs[0])
				medIDs = medIDs[1:]
			}
			if len(hardIDs) > 0 && len(ids) < limit {
				ids = append(ids, hardIDs[0])
				hardIDs = hardIDs[1:]
			}
		}
		return ids, nil
	}

	allIDs, err := a.queryQuestionIDs(subjectID, difficulty)
	if err != nil {
		return nil, err
	}
	shuffleInts(allIDs)
	if len(allIDs) > limit {
		allIDs = allIDs[:limit]
	}
	return allIDs, nil
}

func (a *BotApp) queryQuestionIDs(subjectID int, difficulty string) ([]int, error) {
	rows, err := a.db.Query("SELECT id FROM questions WHERE subject_id = $1 AND difficulty = $2", subjectID, difficulty)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func shuffleInts(arr []int) {
	for i := len(arr) - 1; i > 0; i-- {
		j := rand.Intn(i + 1)
		arr[i], arr[j] = arr[j], arr[i]
	}
}

func (a *BotApp) loadSession(sessID int64) (*QuizSession, error) {
	var s QuizSession
	var qJSON, wrongJSON string
	err := a.db.QueryRow(`
		SELECT id, user_id, username, full_name, subject_id, subject_name, difficulty,
		       question_ids_json, current_index, score, answered_count, wrong_ids_json, status, started_at, updated_at
		FROM sessions WHERE id = $1
	`, sessID).Scan(
		&s.ID, &s.UserID, &s.Username, &s.FullName, &s.SubjectID, &s.SubjectName, &s.Difficulty,
		&qJSON, &s.CurrentIndex, &s.Score, &s.AnsweredCount, &wrongJSON, &s.Status, &s.StartedAt, &s.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(qJSON), &s.QuestionIDs)
	_ = json.Unmarshal([]byte(wrongJSON), &s.WrongIDs)
	return &s, nil
}

func (a *BotApp) saveSession(s *QuizSession) error {
	qJSON, _ := json.Marshal(s.QuestionIDs)
	wrongJSON, _ := json.Marshal(s.WrongIDs)
	_, err := a.db.Exec(`
		UPDATE sessions
		SET current_index = $1, score = $2, answered_count = $3, wrong_ids_json = $4, status = $5, updated_at = NOW()
		WHERE id = $6
	`, s.CurrentIndex, s.Score, s.AnsweredCount, string(wrongJSON), s.Status, s.ID)
	return err
}

func (a *BotApp) loadQuestion(qID int) (*Question, error) {
	var q Question
	var optJSON string
	err := a.db.QueryRow(`
		SELECT id, subject_id, difficulty, prompt, options_json, correct_idx, hint, explanation
		FROM questions WHERE id = $1
	`, qID).Scan(&q.ID, &q.SubjectID, &q.Difficulty, &q.Prompt, &optJSON, &q.CorrectIdx, &q.Hint, &q.Explanation)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(optJSON), &q.Options)
	return &q, nil
}

// Control panel layout matching the requested style:
// Row 1 (5 buttons): hint (+/💡), repeat (↻), difficulty/speed (1x), finish (□), skip/next (▷▷|)
// Row 2 (3 buttons): +10/save (10 ▸▸), pause (||), -10/prev (◂◂ 10)
// Row 3 (full width): source channel URL
// Row 4 (full width): close (×)
func (a *BotApp) buildControlKeyboard(sessID int64, diff string) *InlineKeyboardMarkup {
	sid := strconv.FormatInt(sessID, 10)
	diffBadge := "1x"
	switch diff {
	case "easy":
		diffBadge = "E·1x"
	case "medium":
		diffBadge = "M·1x"
	case "hard":
		diffBadge = "H·1x"
	case "mixed":
		diffBadge = "Mix"
	}

	return &InlineKeyboardMarkup{
		InlineKeyboard: [][]InlineButton{
			{
				{Text: "+", CallbackData: "ctrl_hint_" + sid},
				{Text: "↻", CallbackData: "ctrl_repeat_" + sid},
				{Text: diffBadge, CallbackData: "ctrl_speed_" + sid},
				{Text: "□", CallbackData: "ctrl_finish_" + sid},
				{Text: "▷▷|", CallbackData: "ctrl_next_" + sid},
			},
			{
				{Text: "10 ▸▸", CallbackData: "ctrl_plus10_" + sid},
				{Text: "||", CallbackData: "ctrl_pause_" + sid},
				{Text: "◂◂ 10", CallbackData: "ctrl_minus10_" + sid},
			},
			{
				{Text: "↗ قناة السورس", URL: a.cfg.SourceChannelURL},
			},
			{
				{Text: "×", CallbackData: "ctrl_close_" + sid},
			},
		},
	}
}

func (a *BotApp) sendQuestionPoll(chatID int64, sessID int64) {
	sess, err := a.loadSession(sessID)
	if err != nil {
		return
	}
	if sess.CurrentIndex >= len(sess.QuestionIDs) {
		a.finishQuiz(chatID, sess)
		return
	}

	qID := sess.QuestionIDs[sess.CurrentIndex]
	q, err := a.loadQuestion(qID)
	if err != nil || len(q.Options) < 2 {
		a.sendText(chatID, "تعذر تحميل السؤال الحالي.", nil)
		return
	}

	header := fmt.Sprintf("📝 *%s* — السؤال *%d* من *%d* (%s)\n", escapeMD(sess.SubjectName), sess.CurrentIndex+1, len(sess.QuestionIDs), arabicDifficulty(q.Difficulty))
	a.sendText(chatID, header, nil)

	pollID, msgID, err := a.sendQuizPoll(chatID, q.Prompt, q.Options, q.CorrectIdx, q.Explanation, a.buildControlKeyboard(sess.ID, sess.Difficulty))
	if err != nil {
		a.sendText(chatID, "تعذر إرسال الاستفتاء، جرب مرة أخرى.", nil)
		return
	}

	a.mu.Lock()
	a.pollToSess[pollID] = sess.ID
	a.msgToSess[fmt.Sprintf("%d:%d", chatID, msgID)] = sess.ID
	a.mu.Unlock()
}

func (a *BotApp) handlePollAnswer(ans *TGPollAnswer) {
	a.mu.Lock()
	sessID, ok := a.pollToSess[ans.PollID]
	a.mu.Unlock()
	if !ok {
		return
	}

	sess, err := a.loadSession(sessID)
	if err != nil || sess.Status != "active" {
		return
	}
	if sess.CurrentIndex >= len(sess.QuestionIDs) {
		return
	}

	qID := sess.QuestionIDs[sess.CurrentIndex]
	q, err := a.loadQuestion(qID)
	if err != nil {
		return
	}

	selected := -1
	if len(ans.OptionIDs) > 0 {
		selected = ans.OptionIDs[0]
	}

	sess.AnsweredCount++
	if selected == q.CorrectIdx {
		sess.Score++
	} else {
		sess.WrongIDs = append(sess.WrongIDs, q.ID)
		_, _ = a.db.Exec("UPDATE questions SET wrong_count = wrong_count + 1 WHERE id = $1", q.ID)
	}

	sess.CurrentIndex++
	_ = a.saveSession(sess)

	if sess.CurrentIndex >= len(sess.QuestionIDs) {
		a.finishQuiz(ans.User.ID, sess)
	} else {
		a.sendQuestionPoll(ans.User.ID, sess.ID)
	}
}

func (a *BotApp) handleQuizControl(cb *TGCallback, chatID int64, sessID int64, action string) {
	sess, err := a.loadSession(sessID)
	if err != nil {
		return
	}
	if sess.CurrentIndex >= len(sess.QuestionIDs) {
		a.finishQuiz(chatID, sess)
		return
	}

	q, err := a.loadQuestion(sess.QuestionIDs[sess.CurrentIndex])
	if err != nil {
		return
	}

	switch action {
	case "hint":
		_ = a.answerCallback(cb.ID, "💡 تلميح: "+q.Hint, true)

	case "repeat":
		a.sendQuestionPoll(chatID, sess.ID)

	case "speed":
		_ = a.answerCallback(cb.ID, fmt.Sprintf("الوضع الحالي: %s | التقدم: %d/%d", arabicDifficulty(sess.Difficulty), sess.CurrentIndex+1, len(sess.QuestionIDs)), false)

	case "finish":
		a.finishQuiz(chatID, sess)

	case "next":
		sess.CurrentIndex++
		_ = a.saveSession(sess)
		a.sendQuestionPoll(chatID, sess.ID)

	case "plus10":
		// Save current question AND jump forward up to 10 questions
		_, _ = a.db.Exec("INSERT INTO saved_questions (user_id, question_id) VALUES ($1, $2) ON CONFLICT DO NOTHING", sess.UserID, q.ID)
		sess.CurrentIndex += 10
		if sess.CurrentIndex > len(sess.QuestionIDs) {
			sess.CurrentIndex = len(sess.QuestionIDs)
		}
		_ = a.saveSession(sess)
		_ = a.answerCallback(cb.ID, "💾 تم حفظ السؤال والتقدم 10 أسئلة", false)
		a.sendQuestionPoll(chatID, sess.ID)

	case "pause":
		sess.Status = "paused"
		_ = a.saveSession(sess)
		a.sendText(chatID, fmt.Sprintf("⏸️ *تم إيقاف الاختبار مؤقتاً وحفظ تقدمك* (%d/%d).\nيمكنك متابعته لاحقاً من القائمة الرئيسية.", sess.CurrentIndex, len(sess.QuestionIDs)), nil)
		a.sendMainMenu(chatID, sess.UserID)

	case "minus10":
		sess.CurrentIndex -= 10
		if sess.CurrentIndex < 0 {
			sess.CurrentIndex = 0
		}
		_ = a.saveSession(sess)
		a.sendQuestionPoll(chatID, sess.ID)

	case "close":
		if cb.Message != nil {
			_ = a.deleteMessage(chatID, cb.Message.MessageID)
		}
	}
}

func (a *BotApp) finishQuiz(chatID int64, sess *QuizSession) {
	if sess.Status == "finished" {
		return
	}
	sess.Status = "finished"
	_ = a.saveSession(sess)

	total := len(sess.QuestionIDs)
	pct := 0.0
	if total > 0 {
		pct = (float64(sess.Score) / float64(total)) * 100.0
	}
	duration := time.Since(sess.StartedAt).Round(time.Second)

	studentMsg := fmt.Sprintf(
		"🏁 *انتهى الاختبار!*\n\n"+
			"📘 *المادة:* %s\n"+
			"🎯 *المستوى:* %s\n"+
			"📊 *النتيجة:* *%d* من *%d* (%.1f%%)\n"+
			"⏱️ *المدة:* %s",
		escapeMD(sess.SubjectName), arabicDifficulty(sess.Difficulty), sess.Score, total, pct, duration.String(),
	)

	var buttons [][]InlineButton
	if len(sess.WrongIDs) > 0 {
		buttons = append(buttons, []InlineButton{
			{Text: fmt.Sprintf("🔍 مراجعة الأخطاء (%d)", len(sess.WrongIDs)), CallbackData: fmt.Sprintf("review_wrong_%d", sess.ID)},
		})
	}
	buttons = append(buttons, []InlineButton{
		{Text: "🏠 القائمة الرئيسية", CallbackData: "main_menu"},
	})

	a.sendText(chatID, studentMsg, &InlineKeyboardMarkup{InlineKeyboard: buttons})

	// Send detailed report to Admin
	if a.cfg.AdminID != 0 {
		wrongSummary := "لا توجد أخطاء"
		if len(sess.WrongIDs) > 0 {
			var nums []string
			for _, wID := range sess.WrongIDs {
				nums = append(nums, fmt.Sprintf("#%d", wID))
			}
			wrongSummary = strings.Join(nums, ", ")
		}

		adminReport := fmt.Sprintf(
			"📩 *تقرير نتيجة طالب جديد*\n\n"+
				"👤 *الاسم:* %s\n"+
				"🔗 *المعرف:* %s\n"+
				"🆔 *الآيدي:* `%d`\n"+
				"📘 *المادة:* %s\n"+
				"🎯 *المستوى:* %s\n"+
				"📊 *الدرجة:* *%d / %d* (%.1f%%)\n"+
				"⏱️ *المدة:* %s\n"+
				"❌ *معرفات الأسئلة الخاطئة:* %s",
			escapeMD(sess.FullName), escapeMD(sess.Username), sess.UserID,
			escapeMD(sess.SubjectName), arabicDifficulty(sess.Difficulty),
			sess.Score, total, pct, duration.String(), escapeMD(wrongSummary),
		)
		a.sendText(a.cfg.AdminID, adminReport, nil)
	}
}

func (a *BotApp) resumePausedSession(chatID, userID int64) {
	var sessID int64
	err := a.db.QueryRow(`
		SELECT id FROM sessions WHERE user_id = $1 AND status = 'paused' ORDER BY updated_at DESC LIMIT 1
	`, userID).Scan(&sessID)
	if err != nil {
		a.sendText(chatID, "لا يوجد لديك اختبار متوقف مؤقتاً حالياً.", nil)
		return
	}

	sess, err := a.loadSession(sessID)
	if err != nil {
		return
	}
	sess.Status = "active"
	_ = a.saveSession(sess)
	a.sendQuestionPoll(chatID, sess.ID)
}

func (a *BotApp) sendSavedQuestions(chatID, userID int64) {
	rows, err := a.db.Query(`
		SELECT q.id, q.prompt
		FROM saved_questions sq
		JOIN questions q ON q.id = sq.question_id
		WHERE sq.user_id = $1
		ORDER BY sq.saved_at DESC
		LIMIT 20
	`, userID)
	if err != nil {
		a.sendText(chatID, "تعذر جلب الأسئلة المحفوظة.", nil)
		return
	}
	defer rows.Close()

	var buttons [][]InlineButton
	for rows.Next() {
		var qID int
		var prompt string
		if err := rows.Scan(&qID, &prompt); err == nil {
			short := runeTruncate(prompt, 45)
			buttons = append(buttons, []InlineButton{
				{Text: "💾 " + short, CallbackData: fmt.Sprintf("saved_q_%d", qID)},
			})
		}
	}

	if len(buttons) == 0 {
		a.sendText(chatID, "لم تقم بحفظ أي سؤال بعد. يمكنك حفظ أي سؤال أثناء الاختبار عبر زر `10 ▸▸`.", nil)
		return
	}
	buttons = append(buttons, []InlineButton{{Text: "🏠 رجوع", CallbackData: "main_menu"}})
	a.sendText(chatID, "💾 *الأسئلة المحفوظة للمراجعة:*", &InlineKeyboardMarkup{InlineKeyboard: buttons})
}

func (a *BotApp) sendSingleSavedQuestion(chatID int64, qID int) {
	q, err := a.loadQuestion(qID)
	if err != nil {
		return
	}
	correctAns := ""
	if q.CorrectIdx >= 0 && q.CorrectIdx < len(q.Options) {
		correctAns = q.Options[q.CorrectIdx]
	}
	msg := fmt.Sprintf(
		"📌 *سؤال محفوظ (%s)*\n\n*السؤال:* %s\n\n✅ *الإجابة الصحيحة:* %s\n💡 *تلميح:* %s\n📖 *الشرح:* %s",
		arabicDifficulty(q.Difficulty), escapeMD(q.Prompt), escapeMD(correctAns), escapeMD(q.Hint), escapeMD(q.Explanation),
	)
	a.sendText(chatID, msg, nil)
}

func (a *BotApp) sendWrongReview(chatID int64, sessID int64) {
	sess, err := a.loadSession(sessID)
	if err != nil || len(sess.WrongIDs) == 0 {
		a.sendText(chatID, "لا توجد أخطاء مسجلة في هذا الاختبار.", nil)
		return
	}

	for i, qID := range sess.WrongIDs {
		q, err := a.loadQuestion(qID)
		if err != nil {
			continue
		}
		correctAns := ""
		if q.CorrectIdx >= 0 && q.CorrectIdx < len(q.Options) {
			correctAns = q.Options[q.CorrectIdx]
		}
		msg := fmt.Sprintf(
			"❌ *خطأ #%d*\n*السؤال:* %s\n✅ *الصحيح:* %s\n📖 *التوضيح:* %s",
			i+1, escapeMD(q.Prompt), escapeMD(correctAns), escapeMD(q.Explanation),
		)
		a.sendText(chatID, msg, nil)
	}
}

func (a *BotApp) sendAdminStats(chatID int64) {
	rows, err := a.db.Query(`
		SELECT s.id, s.name, s.questions_per_exam, s.attempt_count, COUNT(q.id)
		FROM subjects s
		LEFT JOIN questions q ON q.subject_id = s.id
		GROUP BY s.id, s.name, s.questions_per_exam, s.attempt_count
		ORDER BY s.attempt_count DESC
	`)
	if err != nil {
		a.sendText(chatID, "تعذر جلب الإحصائيات.", nil)
		return
	}
	defer rows.Close()

	var sb strings.Builder
	sb.WriteString("📊 *إحصائيات المواد والاختبارات*\n\n")
	count := 0
	for rows.Next() {
		var id, perExam, attempts, totalQ int
		var name string
		if err := rows.Scan(&id, &name, &perExam, &attempts, &totalQ); err == nil {
			count++
			sb.WriteString(fmt.Sprintf("%d. *%s* — أسئلة البنك: *%d* | لكل اختبار: *%d* | المحاولات: *%d*\n",
				count, escapeMD(name), totalQ, perExam, attempts))
		}
	}
	if count == 0 {
		sb.WriteString("لا توجد مواد مضافة بعد.")
	}
	a.sendText(chatID, sb.String(), nil)
}

func (a *BotApp) sendDeleteSubjectsMenu(chatID int64) {
	rows, err := a.db.Query("SELECT id, name FROM subjects ORDER BY name ASC")
	if err != nil {
		return
	}
	defer rows.Close()

	var buttons [][]InlineButton
	for rows.Next() {
		var id int
		var name string
		if err := rows.Scan(&id, &name); err == nil {
			buttons = append(buttons, []InlineButton{
				{Text: "🗑️ " + name, CallbackData: fmt.Sprintf("admin_del_%d", id)},
			})
		}
	}
	buttons = append(buttons, []InlineButton{{Text: "↩️ رجوع", CallbackData: "admin_panel"}})
	a.sendText(chatID, "اختر المادة التي تريد حذفها:", &InlineKeyboardMarkup{InlineKeyboard: buttons})
}

func (a *BotApp) processUploadedMaterial(chatID int64, subjectName string, examCount int, doc *TGDocument) {
	a.sendText(chatID, "⏳ جاري تحميل الملف واستخراج النص وتوليد الأسئلة (سهل، متوسط، صعب)...", nil)

	fileBytes, err := a.downloadTelegramFile(doc.FileID)
	if err != nil {
		a.sendText(chatID, "فشل تحميل الملف من تيليغرام: "+err.Error(), nil)
		return
	}

	extractedText, err := extractDocumentText(doc.FileName, fileBytes)
	if err != nil || strings.TrimSpace(extractedText) == "" {
		a.sendText(chatID, "تعذر استخراج نص واضح من الملف. تأكد أن الملف يحتوي على نص قابل للقراءة (PDF/DOCX/TXT).", nil)
		return
	}

	var subjectID int
	err = a.db.QueryRow(`
		INSERT INTO subjects (name, questions_per_exam)
		VALUES ($1, $2)
		ON CONFLICT (name) DO UPDATE SET questions_per_exam = EXCLUDED.questions_per_exam
		RETURNING id
	`, subjectName, examCount).Scan(&subjectID)
	if err != nil {
		a.sendText(chatID, "فشل حفظ بيانات المادة في قاعدة البيانات.", nil)
		return
	}

	chunks := chunkText(extractedText, 4500)
	addedCount := 0

	for _, chunk := range chunks {
		genQuestions, err := a.generateQuestionsWithGemini(subjectName, chunk)
		if err != nil {
			log.Printf("Gemini generation error on chunk: %v", err)
			continue
		}
		for _, gq := range genQuestions {
			diff := strings.ToLower(strings.TrimSpace(gq.Difficulty))
			if diff != "easy" && diff != "medium" && diff != "hard" {
				diff = "medium"
			}
			if len(gq.Options) < 2 || len(gq.Options) > 10 {
				continue
			}
			if gq.CorrectIdx < 0 || gq.CorrectIdx >= len(gq.Options) {
				gq.CorrectIdx = 0
			}
			optJSON, _ := json.Marshal(gq.Options)
			_, err := a.db.Exec(`
				INSERT INTO questions (subject_id, difficulty, prompt, options_json, correct_idx, hint, explanation)
				VALUES ($1, $2, $3, $4, $5, $6, $7)
			`, subjectID, diff, gq.Question, string(optJSON), gq.CorrectIdx, gq.Hint, gq.Explanation)
			if err == nil {
				addedCount++
			}
		}
	}

	a.sendText(chatID, fmt.Sprintf("✅ تم إنشاء/تحديث مادة *%s* وإضافة *%d* سؤال MCQ بنجاح!", escapeMD(subjectName), addedCount), nil)
	a.sendAdminMenu(chatID)
}

func (a *BotApp) generateQuestionsWithGemini(subjectName, textChunk string) ([]GeneratedQuestion, error) {
	url := fmt.Sprintf("https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-flash:generateContent?key=%s", a.cfg.GeminiAPIKey)

	prompt := fmt.Sprintf(`أنت مساعد أكاديمي متخصص في صياغة اختبارات MCQ جامعية دقيقة.
المادة: %s
قم بتوليد أسئلة اختيار من متعدد (4 خيارات لكل سؤال) من النص التالي، ووزعها بالتساوي قدر الإمكان بين المستويات الثلاثة: "easy"، "medium"، "hard".
لكل سؤال اكتب:
- "difficulty": "easy" أو "medium" أو "hard"
- "question": نص السؤال بوضوح
- "options": مصفوفة من 4 خيارات نصية مختصرة وواضحة (كل خيار أقل من 95 حرف)
- "correct_index": رقم الخيار الصحيح من 0 إلى 3
- "hint": تلميح قصير يساعد الطالب دون كشف الجواب مباشرة
- "explanation": شرح مختصر يوضح سبب صحة الإجابة

أعد النتيجة بصيغة JSON صريحة فقط بدون أي نص إضافي أو Markdown fences.

النص:
%s`, subjectName, textChunk)

	payload := map[string]any{
		"contents": []map[string]any{
			{
				"parts": []map[string]any{
					{"text": prompt},
				},
			},
		},
		"generationConfig": map[string]any{
			"responseMimeType": "application/json",
		},
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest("POST", url, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gemini api status %d: %s", resp.StatusCode, string(respBytes))
	}

	var gemResp struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(respBytes, &gemResp); err != nil {
		return nil, err
	}
	if len(gemResp.Candidates) == 0 || len(gemResp.Candidates[0].Content.Parts) == 0 {
		return nil, fmt.Errorf("empty gemini response")
	}

	rawJSON := strings.TrimSpace(gemResp.Candidates[0].Content.Parts[0].Text)
	rawJSON = strings.TrimPrefix(rawJSON, "```json")
	rawJSON = strings.TrimPrefix(rawJSON, "```")
	rawJSON = strings.TrimSuffix(rawJSON, "```")
	rawJSON = strings.TrimSpace(rawJSON)

	var questions []GeneratedQuestion
	if err := json.Unmarshal([]byte(rawJSON), &questions); err != nil {
		return nil, fmt.Errorf("failed parsing generated questions json: %w", err)
	}
	return questions, nil
}

func (a *BotApp) downloadTelegramFile(fileID string) ([]byte, error) {
	getFileURL := fmt.Sprintf("[https://api.telegram.org/bot%s/getFile?file_id=%s](https://api.telegram.org/bot%s/getFile?file_id=%s)", a.cfg.BotToken, fileID)
	resp, err := a.httpClient.Get(getFileURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var info struct {
		OK     bool `json:"ok"`
		Result struct {
			FilePath string `json:"file_path"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil || !info.OK {
		return nil, fmt.Errorf("getFile failed")
	}

	dlURL := fmt.Sprintf("[https://api.telegram.org/file/bot%s/%s](https://api.telegram.org/file/bot%s/%s)", a.cfg.BotToken, info.Result.FilePath)
	dlResp, err := a.httpClient.Get(dlURL)
	if err != nil {
		return nil, err
	}
	defer dlResp.Body.Close()

	return io.ReadAll(dlResp.Body)
}

func extractDocumentText(fileName string, data []byte) (string, error) {
	ext := strings.ToLower(filepath.Ext(fileName))
	tmpFile, err := os.CreateTemp("", "material-*"+ext)
	if err != nil {
		return "", err
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return "", err
	}
	_ = tmpFile.Close()

	switch ext {
	case ".txt", ".md":
		return string(data), nil

	case ".docx":
		r, err := docx.ReadDocxFile(tmpPath)
		if err != nil {
			return "", err
		}
		defer r.Close()
		return r.Editable().GetContent(), nil

	case ".pdf":
		f, r, err := pdf.Open(tmpPath)
		if err != nil {
			return "", err
		}
		defer f.Close()
		var buf bytes.Buffer
		totalPages := r.NumPage()
		for i := 1; i <= totalPages; i++ {
			p := r.Page(i)
			if p.V.IsNull() {
				continue
			}
			txt, err := p.GetPlainText(nil)
			if err == nil {
				buf.WriteString(txt)
				buf.WriteString("\n")
			}
		}
		return buf.String(), nil

	default:
		return string(data), nil
	}
}

func chunkText(text string, maxRunes int) []string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) == 0 {
		return nil
	}
	var chunks []string
	for i := 0; i < len(runes); i += maxRunes {
		end := i + maxRunes
		if end > len(runes) {
			end = len(runes)
		}
		chunks = append(chunks, string(runes[i:end]))
	}
	return chunks
}

func (a *BotApp) sendText(chatID int64, text string, markup *InlineKeyboardMarkup) {
	url := fmt.Sprintf("[https://api.telegram.org/bot%s/sendMessage](https://api.telegram.org/bot%s/sendMessage)", a.cfg.BotToken)
	payload := map[string]any{
		"chat_id":    chatID,
		"text":       text,
		"parse_mode": "Markdown",
	}
	if markup != nil {
		payload["reply_markup"] = markup
	}
	body, _ := json.Marshal(payload)
	resp, err := a.httpClient.Post(url, "application/json", bytes.NewReader(body))
	if err == nil && resp != nil {
		defer resp.Body.Close()
	}
}

func (a *BotApp) sendQuizPoll(chatID int64, question string, options []string, correctIdx int, explanation string, markup *InlineKeyboardMarkup) (string, int, error) {
	url := fmt.Sprintf("[https://api.telegram.org/bot%s/sendPoll](https://api.telegram.org/bot%s/sendPoll)", a.cfg.BotToken)
	payload := map[string]any{
		"chat_id":                 chatID,
		"question":                runeTruncate(question, 290),
		"options":                 options,
		"type":                    "quiz",
		"correct_option_id":       correctIdx,
		"explanation":             runeTruncate(explanation, 195),
		"is_anonymous":            false,
		"disable_notification":      true,
	}
	if markup != nil {
		payload["reply_markup"] = markup
	}

	body, _ := json.Marshal(payload)
	resp, err := a.httpClient.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()

	var result struct {
		OK     bool `json:"ok"`
		Result struct {
			MessageID int `json:"message_id"`
			Poll      struct {
				ID string `json:"id"`
			} `json:"poll"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", 0, err
	}
	if !result.OK {
		return "", 0, fmt.Errorf("sendPoll failed")
	}
	return result.Result.Poll.ID, result.Result.MessageID, nil
}

func (a *BotApp) answerCallback(callbackID, text string, showAlert bool) error {
	url := fmt.Sprintf("[https://api.telegram.org/bot%s/answerCallbackQuery](https://api.telegram.org/bot%s/answerCallbackQuery)", a.cfg.BotToken)
	payload := map[string]any{
		"callback_query_id": callbackID,
		"text":              runeTruncate(text, 195),
		"show_alert":        showAlert,
	}
	body, _ := json.Marshal(payload)
	resp, err := a.httpClient.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

func (a *BotApp) deleteMessage(chatID int64, messageID int) error {
	url := fmt.Sprintf("[https://api.telegram.org/bot%s/deleteMessage](https://api.telegram.org/bot%s/deleteMessage)", a.cfg.BotToken)
	payload := map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
	}
	body, _ := json.Marshal(payload)
	resp, err := a.httpClient.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

func arabicDifficulty(d string) string {
	switch d {
	case "easy":
		return "سهل"
	case "medium":
		return "متوسط"
	case "hard":
		return "صعب"
	case "mixed":
		return "مختلط"
	default:
		return d
	}
}

func runeTruncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

func escapeMD(s string) string {
	replacer := strings.NewReplacer(
		"_", "\\_",
		"*", "\\*",
		"`", "\\`",
		"[", "\\[",
	)
	return replacer.Replace(s)
}
