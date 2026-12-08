package main

// Reproducción con VLC: Lumbrera abre VLC a pantalla completa en la pantalla del
// proyector y lo controla por su interfaz HTTP local (solo 127.0.0.1, clave aleatoria).

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

const puertoVLC = 8095

var (
	vlcMu    sync.Mutex
	vlcCmd   *exec.Cmd
	vlcClave string
	vlcGen   int
)

func rutaVLC(pref string) string {
	cands := []string{pref,
		filepath.Join(os.Getenv("ProgramFiles"), `VideoLAN\VLC\vlc.exe`),
		filepath.Join(os.Getenv("ProgramFiles(x86)"), `VideoLAN\VLC\vlc.exe`),
		"/usr/bin/vlc",
	}
	for _, c := range cands {
		if c == "" {
			continue
		}
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	return ""
}

func vlcReproducir(a *App, ruta, tipo string, bucle bool, volumen int, pos float64) error {
	exe := rutaVLC(a.cfg.VLC)
	if exe == "" {
		return errors.New("VLC no está instalado")
	}
	vlcDetener()
	vlcMu.Lock()
	defer vlcMu.Unlock()
	vlcClave = tokenAleatorio()
	args := []string{"--no-one-instance", "--extraintf=http", "--http-host=127.0.0.1",
		fmt.Sprintf("--http-port=%d", puertoVLC), "--http-password=" + vlcClave,
		"--no-qt-privacy-ask", "--no-qt-error-dialogs", "--no-video-title-show"}
	if tipo == "audio" {
		args = append(args, "--intf=dummy", "--dummy-quiet", "--no-video")
	} else {
		// pantalla del proyector: la elegida en Ajustes o la que no es principal
		ps := listarPantallas()
		idx := -1
		if a.cfg.PantallaProyector > 0 && a.cfg.PantallaProyector <= len(ps) {
			idx = a.cfg.PantallaProyector - 1
		} else {
			for i, p := range ps {
				if !p.Principal {
					idx = i
					break
				}
			}
		}
		args = append(args, "--fullscreen", "--qt-minimal-view", "--no-qt-fs-controller", "--no-osd")
		if idx >= 0 {
			p := ps[idx]
			args = append(args, fmt.Sprintf("--qt-fullscreen-screennumber=%d", idx),
				fmt.Sprintf("--video-x=%d", p.X+50), fmt.Sprintf("--video-y=%d", p.Y+50))
		}
	}
	if bucle {
		args = append(args, "--loop")
	} else {
		args = append(args, "--play-and-exit")
	}
	if pos > 0 {
		args = append(args, fmt.Sprintf("--start-time=%.1f", pos))
	}
	args = append(args, ruta)
	cmd := exec.Command(exe, args...)
	if err := cmd.Start(); err != nil {
		return err
	}
	vlcCmd = cmd
	vlcGen++
	gen := vlcGen
	logf("VLC abierto: %s", filepath.Base(ruta))
	go func() {
		// fijar volumen cuando la interfaz HTTP esté lista
		for i := 0; i < 20; i++ {
			time.Sleep(300 * time.Millisecond)
			if vlcComando("volume", fmt.Sprintf("%d", volumen*256/100)) == nil {
				break
			}
		}
	}()
	go func() {
		cmd.Wait()
		vlcMu.Lock()
		propio := gen == vlcGen
		if propio {
			vlcCmd = nil
		}
		vlcMu.Unlock()
		if propio {
			// VLC se cerró (terminó el archivo o lo cerraron a mano)
			a.mu.Lock()
			m := &a.estado.Medio
			if m.Motor == "vlc" && m.Estado != "detenido" {
				m.Estado, m.Pos, m.Ref = "detenido", 0, time.Now().UnixMilli()
				m.Rev++
				a.emitir()
			}
			a.mu.Unlock()
		}
	}()
	return nil
}

func vlcComando(cmd, val string) error {
	vlcMu.Lock()
	clave := vlcClave
	activo := vlcCmd != nil
	vlcMu.Unlock()
	if !activo {
		return errors.New("VLC no está abierto")
	}
	q := url.Values{"command": {cmd}}
	if val != "" {
		q.Set("val", val)
	}
	req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/requests/status.json?%s", puertoVLC, q.Encode()), nil)
	req.SetBasicAuth("", clave)
	cli := http.Client{Timeout: 2 * time.Second}
	r, err := cli.Do(req)
	if err != nil {
		return err
	}
	r.Body.Close()
	if r.StatusCode != 200 {
		return fmt.Errorf("VLC respondió %s", r.Status)
	}
	return nil
}

func vlcDetener() {
	vlcMu.Lock()
	cmd := vlcCmd
	vlcCmd = nil
	vlcGen++
	vlcMu.Unlock()
	if cmd != nil && cmd.Process != nil {
		cmd.Process.Kill()
	}
}

// vlcEstado entrega tiempo y duración que informa VLC, para la barra de progreso.
func vlcEstado() map[string]any {
	vlcMu.Lock()
	clave := vlcClave
	activo := vlcCmd != nil
	vlcMu.Unlock()
	if !activo {
		return map[string]any{"activo": false}
	}
	req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/requests/status.json", puertoVLC), nil)
	req.SetBasicAuth("", clave)
	cli := http.Client{Timeout: 1500 * time.Millisecond}
	r, err := cli.Do(req)
	if err != nil {
		return map[string]any{"activo": true}
	}
	defer r.Body.Close()
	var s struct {
		Time   float64 `json:"time"`
		Length float64 `json:"length"`
		State  string  `json:"state"`
	}
	json.NewDecoder(r.Body).Decode(&s)
	return map[string]any{"activo": true, "tiempo": s.Time, "duracion": s.Length, "estado": s.State}
}
