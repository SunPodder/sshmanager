package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Server is one saved SSH connection. Field tags preserve servers.json compatibility.
type Server struct {
	Alias    string `json:"alias"`
	IP       string `json:"ip"`
	Host     string `json:"host,omitempty"`
	User     string `json:"user"`
	Password string `json:"password"`
	Port     int    `json:"port,omitempty"`
}

func Path() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "sshmanager", "servers.json"), nil
}

func Load(path string) ([]Server, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return []Server{}, nil
	}
	if err != nil {
		return nil, err
	}
	var servers []Server
	if err := json.Unmarshal(data, &servers); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return servers, nil
}

func Save(path string, servers []Server) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(servers, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0600)
}

func Endpoint(server Server) string {
	if server.IP != "" {
		return server.IP
	}
	return server.Host
}

func Find(servers []Server, key string) (*Server, error) {
	for i := range servers {
		if servers[i].Alias == key || servers[i].IP == key || servers[i].Host == key {
			return &servers[i], nil
		}
	}
	return nil, fmt.Errorf("server not found: %s", key)
}
