// Сервер спільної історії перегляду для Кінотолоки.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

const (
	// maxClockSkew — за більшої різниці годинників «новіший запис» нічого
	// не означає. Вона ж не дає повторити давно перехоплений запит.
	maxClockSkew = 10 * time.Minute
)

func logf(format string, args ...any) { log.Printf(format, args...) }

func newHandler(h *History, server *Server) (http.Handler, error) {
	now := server.now
	box, err := newBox(h.state.Code)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "Сервер Кінотолоки працює.")
	})
	mux.HandleFunc("POST /v1/sync", func(w http.ResponseWriter, r *http.Request) {
		message, done, err := server.gate.read(w, r, maxBody)
		if err != nil {
			writeError(w, err)
			return
		}
		defer done()
		plain, err := box.open(message, requestData)
		if err != nil {
			http.Error(w, "wrong code", http.StatusUnauthorized)
			return
		}
		var req syncRequest
		if err := json.Unmarshal(plain, &req); err != nil {
			http.Error(w, "wrong request", http.StatusBadRequest)
			return
		}
		at := now()
		if at.Sub(time.Unix(req.Now, 0)).Abs() > maxClockSkew {
			http.Error(w, "clocks differ", http.StatusConflict)
			return
		}
		res, err := h.Sync(req, at.Unix())
		if err != nil {
			log.Printf("Не вдалося зберегти історію: %v", err)
			http.Error(w, "cannot save", http.StatusInternalServerError)
			return
		}
		body, err := json.Marshal(res)
		if err == nil {
			body, err = box.seal(body, responseData(message))
		}
		if err != nil {
			log.Printf("Не вдалося відповісти: %v", err)
			http.Error(w, "cannot answer", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write(body)
	})
	server.register(mux)
	return mux, nil
}

// spaced розбиває код на групи по чотири цифри.
func spaced(code string) string {
	var groups []string
	for ; len(code) > 4; code = code[4:] {
		groups = append(groups, code[:4])
	}
	return strings.Join(append(groups, code), " ")
}

func run() error {
	dir := flag.String("data", ".", "тека з історією")
	addr := flag.String("addr", ":8787", "адреса, на якій слухати")
	maxMB := flag.Int64("max-mb", 2048, "скільки мегабайтів можуть зайняти акаунти")
	flag.Parse()

	history, err := openHistory(*dir)
	if err != nil {
		return fmt.Errorf("не вдалося відкрити історію: %w", err)
	}
	accounts, err := openAccounts(*dir, *maxMB<<20, time.Now())
	if err != nil {
		return fmt.Errorf("не вдалося відкрити акаунти: %w", err)
	}
	handler, err := newHandler(history, newServer(accounts, time.Now))
	if err != nil {
		return err
	}
	log.Printf("Сервер Кінотолоки слухає %s", *addr)
	log.Printf("Код для застосунку 1.11 (новіші обходяться без нього): %s", spaced(history.state.Code))

	server := &http.Server{
		Addr:              *addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       time.Minute,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	failed := make(chan error, 1)
	go func() { failed <- server.ListenAndServe() }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
