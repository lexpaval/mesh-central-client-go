package config

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/adrg/xdg"
	"github.com/spf13/viper"
)

var configPath = xdg.ConfigHome + "/mcc"
var configName = "meshcentral-client"
var configType = "json"

const keyringService = "meshcentral-client"

// DefaultConfigPath constant containing default path to config file
var DefaultConfigPath = configPath + "/" + configName + "." + configType

// CreateConfig writes a new config file holding p as its only and default
// profile, named "default" when p has no name.
func CreateConfig(p Profile, password string) error {
	if p.Name == "" {
		p.Name = "default"
	}
	// Create profile without password in config
	viper.Set("profiles", []Profile{{Name: p.Name, Server: p.Server, Username: p.Username, SSO: p.SSO, Description: p.Description}})
	viper.Set("default_profile", p.Name)

	// Create directory if it does not exist
	path := filepath.Dir(viper.ConfigFileUsed())
	if _, err := os.Stat(path); os.IsNotExist(err) {
		if err := os.MkdirAll(path, 0700); err != nil {
			return err
		}
	}

	// Write config first
	if err := viper.WriteConfig(); err != nil {
		return err
	}

	// Store secrets in keyring, SSO profiles get a login token on first login
	if p.LoginKey != "" {
		if err := p.SetLoginKey(p.LoginKey); err != nil {
			return err
		}
	}
	if password == "" {
		return nil
	}
	return p.SetPassword(password)
}

func LoadConfig() error {
	viper.SetConfigType(configType)

	if viper.ConfigFileUsed() == "" {
		viper.SetConfigName(configName)
		viper.AddConfigPath(configPath)
	}

	viper.SetDefault("default_profile", "default")
	viper.SetDefault("profiles", []map[string]interface{}{
		{
			"name":     "default",
			"server":   "",
			"username": "",
		},
	})

	if err := viper.ReadInConfig(); err != nil {
		return err
	}
	migrateKeyring()
	return nil
}

func GetConfigPath() string {
	return viper.ConfigFileUsed()
}

func GetConfigJSON() (*string, error) {
	configJSON, err := json.MarshalIndent(viper.AllSettings(), "", "  ")
	if err != nil {
		return nil, err
	}
	configString := string(configJSON)
	return &configString, nil
}

func SaveConfig() error {
	return viper.WriteConfig()
}
