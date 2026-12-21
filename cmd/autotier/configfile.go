package main

// Config file plano (subconjunto YAML de una sola palanca por linea, stdlib
// puro): "clave: valor" por linea, comentarios con #, comillas opcionales.
// Sin dependencias YAML: el archivo es plano a proposito (como env files).
//
// Precedencia: flag > env > file > default. Claves desconocidas o lineas
// sin ':' son ERROR (fail-loud, como deny/min-tier): un typo en el archivo
// nunca se ignora en silencio.

import (
	"fmt"
	"os"
	"sort"
	"strings"
)

// knownConfigKeys: las claves que el archivo puede fijar (mismas que flags).
var knownConfigKeys = map[string]bool{
	"port": true, "upstream": true, "mock": true, "log": true, "mode": true,
	"min-tier": true, "max-cost": true, "deny": true, "agents-dir": true,
	"learn": true, "api-key": true, "proxy-key": true, "rate-limit": true,
	"cache-max": true, "log-max-mb": true, "quiet": true,
	"timeout-haiku": true, "timeout-balanced": true, "timeout-frontier": true,
}

func parseConfigContent(content string) (map[string]string, error) {
	out := map[string]string{}
	for i, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		idx := strings.Index(line, ":")
		if idx < 0 {
			return nil, fmt.Errorf("linea %d sin ':': %q", i+1, line)
		}
		key := strings.TrimSpace(line[:idx])
		val := strings.TrimSpace(line[idx+1:])
		if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') {
			// Entre comillas: el valor termina en la comilla de cierre;
			// todo lo demas en la linea es comentario.
			if end := strings.IndexByte(val[1:], val[0]); end >= 0 {
				val = val[1 : 1+end]
			} else {
				val = strings.Trim(val, `"'`)
			}
		} else {
			if hash := strings.Index(val, " #"); hash >= 0 {
				val = strings.TrimSpace(val[:hash])
			}
		}
		if !knownConfigKeys[key] {
			known := make([]string, 0, len(knownConfigKeys))
			for k := range knownConfigKeys {
				known = append(known, k)
			}
			sort.Strings(known)
			return nil, fmt.Errorf("clave desconocida %q (validas: %s)", key, strings.Join(known, ", "))
		}
		out[key] = val
	}
	return out, nil
}

func loadConfigFile(path string) (map[string]string, error) {
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	m, err := parseConfigContent(string(b))
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return m, nil
}
