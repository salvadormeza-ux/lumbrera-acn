package main

// Videos y audios: galería (datos/multimedia) y reproducción en el proyector
// (motor integrado) o con VLC a pantalla completa en la 2ª pantalla.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type MedioEstado struct {
	Archivo string  `json:"archivo"`
	Tipo    string  `json:"tipo"`   // video | audio
	Estado  string  `json:"estado"` // reproduciendo | pausado | detenido
	Pos     float64 `json:"pos"`    // segundos al momento «Ref»
	Ref     int64   `json:"ref"`    // ms del servidor
	Bucle   bool    `json:"bucle"`
	Volumen int     `json:"volumen"` // 0-100
	Motor   string  `json:"motor"`   // integrado | vlc
	Rev     int64   `json:"rev"`
}

type MedioInfo struct {
	Nombre string `json:"nombre"`
	Tipo   string `json:"tipo"`
	Bytes  int64  `json:"bytes"`
	Fecha  int64  `json:"fecha"`
}

func tipoMedio(n string) string {
	switch strings.ToLower(filepath.Ext(n)) {
	case ".mp4", ".m4v", ".webm", ".mov", ".mkv", ".avi", ".wmv", ".mpg", ".mpeg", ".ogv":
		return "video"
	case ".mp3", ".m4a", ".aac", ".wav", ".ogg", ".oga", ".opus", ".flac", ".wma":
		return "audio"
	}
	return ""
}

func (a *App) dirMedios() string { return filepath.Join(a.datos, "multimedia") }

func (a *App) listarMedios() []MedioInfo {
	ents, _ := os.ReadDir(a.dirMedios())
	out := []MedioInfo{}
	for _, e := range ents {
		t := tipoMedio(e.Name())
		if e.IsDir() || t == "" {
			continue
		}
		inf, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, MedioInfo{e.Name(), t, inf.Size(), inf.ModTime().UnixMilli()})
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Nombre) < strings.ToLower(out[j].Nombre) })
	return out
}

// subirMedios recibe archivos grandes en streaming (sin cargarlos en memoria).
func (a *App) subirMedios(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<30)
	mr, err := r.MultipartReader()
	if err != nil {
		jsonError(w, 400, "envío inválido")
		return
	}
	dir := a.dirMedios()
	os.MkdirAll(dir, 0o755)
	subidos, errores := []string{}, []string{}
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			errores = append(errores, "envío interrumpido: "+err.Error())
			break
		}
		if p.FormName() != "archivos" || p.FileName() == "" {
			continue
		}
		orig := filepath.Base(p.FileName())
		if tipoMedio(orig) == "" {
			errores = append(errores, orig+": use MP4, WEBM, MOV, MKV, AVI, WMV (video) o MP3, M4A, WAV, OGG, FLAC, WMA (audio)")
			continue
		}
		ext := strings.ToLower(filepath.Ext(orig))
		base := nombreArchivoSeguro(strings.TrimSuffix(orig, filepath.Ext(orig)))
		nombre := base + ext
		for k := 2; ; k++ {
			if _, err := os.Stat(filepath.Join(dir, nombre)); errors.Is(err, os.ErrNotExist) {
				break
			}
			nombre = fmt.Sprintf("%s_%d%s", base, k, ext)
		}
		tmp := filepath.Join(dir, nombre+".subiendo")
		dst, err := os.Create(tmp)
		if err != nil {
			errores = append(errores, orig+": "+err.Error())
			continue
		}
		_, err = io.Copy(dst, p)
		dst.Close()
		if err == nil {
			err = os.Rename(tmp, filepath.Join(dir, nombre))
		}
		if err != nil {
			os.Remove(tmp)
			errores = append(errores, orig+": "+err.Error())
			continue
		}
		subidos = append(subidos, nombre)
	}
	jsonOK(w, map[string]any{"subidos": subidos, "errores": errores})
}

// posActual calcula la posición en segundos ahora (requiere a.mu).
func (m *MedioEstado) posActual() float64 {
	if m.Estado == "reproduciendo" {
		return m.Pos + float64(time.Now().UnixMilli()-m.Ref)/1000
	}
	return m.Pos
}

func (a *App) rutasMedios(mux *http.ServeMux) {
	mux.HandleFunc("GET /multimedia/{nombre}", func(w http.ResponseWriter, r *http.Request) {
		n := filepath.Base(r.PathValue("nombre"))
		if tipoMedio(n) == "" {
			http.NotFound(w, r)
			return
		}
		// ServeFile admite Range: el proyector puede adelantar y retroceder
		http.ServeFile(w, r, filepath.Join(a.dirMedios(), n))
	})
	mux.HandleFunc("GET /api/medios", a.conAuth(func(w http.ResponseWriter, r *http.Request) {
		jsonOK(w, map[string]any{"medios": a.listarMedios(), "vlc": rutaVLC(a.cfg.VLC) != "", "motor": a.motor()})
	}))
	mux.HandleFunc("POST /api/medios", a.conAuth(a.subirMedios))
	mux.HandleFunc("DELETE /api/medios/{nombre}", a.conAuth(func(w http.ResponseWriter, r *http.Request) {
		n := filepath.Base(r.PathValue("nombre"))
		if tipoMedio(n) == "" {
			jsonError(w, 400, "nombre inválido")
			return
		}
		a.mu.Lock()
		enUso := a.estado.Medio.Archivo == n && a.estado.Medio.Estado != "detenido"
		a.mu.Unlock()
		if enUso {
			jsonError(w, 409, "Detenga la reproducción antes de borrar este archivo")
			return
		}
		if err := os.Remove(filepath.Join(a.dirMedios(), n)); err != nil && !errors.Is(err, os.ErrNotExist) {
			jsonError(w, 500, err.Error())
			return
		}
		jsonOK(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/medio", a.conAuth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Accion  string   `json:"accion"` // reproducir | pausa | continuar | detener | ir | volumen | bucle
			Archivo string   `json:"archivo"`
			Pos     *float64 `json:"pos"`
			Volumen *int     `json:"volumen"`
			Bucle   *bool    `json:"bucle"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
			jsonError(w, 400, "datos inválidos")
			return
		}
		if err := a.controlarMedio(req.Accion, filepath.Base(req.Archivo), req.Pos, req.Volumen, req.Bucle); err != nil {
			jsonError(w, 400, err.Error())
			return
		}
		jsonOK(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("GET /api/medio/vlc", a.conAuth(func(w http.ResponseWriter, r *http.Request) {
		jsonOK(w, vlcEstado())
	}))
}

func (a *App) motor() string {
	if a.cfg.Motor == "vlc" && rutaVLC(a.cfg.VLC) != "" {
		return "vlc"
	}
	return "integrado"
}

func (a *App) controlarMedio(accion, archivo string, pos *float64, vol *int, bucle *bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	m := &a.estado.Medio
	ahora := time.Now().UnixMilli()
	switch accion {
	case "reproducir":
		if tipoMedio(archivo) == "" {
			return errors.New("archivo no válido")
		}
		if _, err := os.Stat(filepath.Join(a.dirMedios(), archivo)); err != nil {
			return errors.New("el archivo ya no está en la carpeta multimedia")
		}
		if m.Motor == "vlc" && m.Estado != "detenido" {
			vlcDetener()
		}
		motor := a.motor()
		m.Archivo, m.Tipo, m.Estado, m.Pos, m.Ref, m.Motor = archivo, tipoMedio(archivo), "reproduciendo", 0, ahora, motor
		if m.Volumen == 0 {
			m.Volumen = 100
		}
		if pos != nil && *pos > 0 {
			m.Pos = *pos
		}
		if motor == "vlc" {
			if err := vlcReproducir(a, filepath.Join(a.dirMedios(), archivo), m.Tipo, m.Bucle, m.Volumen, m.Pos); err != nil {
				m.Estado = "detenido"
				a.emitir()
				return fmt.Errorf("no se pudo abrir VLC: %v", err)
			}
		}
		if m.Tipo == "video" && a.estado.Modo != "negro" {
			a.estado.Modo = "texto"
		}
	case "pausa":
		if m.Estado == "reproduciendo" {
			m.Pos, m.Ref, m.Estado = m.posActual(), ahora, "pausado"
			if m.Motor == "vlc" {
				vlcComando("pl_forcepause", "")
			}
		}
	case "continuar":
		if m.Estado == "pausado" {
			m.Ref, m.Estado = ahora, "reproduciendo"
			if m.Motor == "vlc" {
				vlcComando("pl_forceresume", "")
			}
		}
	case "detener":
		if m.Motor == "vlc" && m.Estado != "detenido" {
			vlcDetener()
		}
		m.Estado, m.Pos, m.Ref = "detenido", 0, ahora
	case "ir":
		if pos == nil || m.Estado == "detenido" {
			return nil
		}
		m.Pos, m.Ref = *pos, ahora
		if m.Motor == "vlc" {
			vlcComando("seek", fmt.Sprintf("%d", int(*pos)))
		}
	case "volumen":
		if vol != nil {
			v := *vol
			if v < 0 {
				v = 0
			}
			if v > 100 {
				v = 100
			}
			m.Volumen = v
			if m.Motor == "vlc" {
				vlcComando("volume", fmt.Sprintf("%d", v*256/100))
			}
		}
	case "bucle":
		if bucle != nil {
			m.Bucle = *bucle
			if m.Motor == "vlc" && m.Estado != "detenido" {
				vlcComando("pl_repeat", "")
			}
		}
	case "terminado": // el proyector avisa que el archivo llegó al final
		if !m.Bucle {
			m.Estado, m.Pos, m.Ref = "detenido", 0, ahora
		}
	default:
		return errors.New("acción desconocida")
	}
	m.Rev++
	a.emitir()
	return nil
}
