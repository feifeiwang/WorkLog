package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

// API 密钥使用 Windows DPAPI 按当前用户加密，避免以明文写入 工作记录.json。
var (
	crypt32sys           = syscall.NewLazyDLL("crypt32.dll")
	kernel32SecretSys    = syscall.NewLazyDLL("kernel32.dll")
	procCryptProtectData = crypt32sys.NewProc("CryptProtectData")
	procCryptUnprotect   = crypt32sys.NewProc("CryptUnprotectData")
	procLocalFreeSecret  = kernel32SecretSys.NewProc("LocalFree")
)

type secretDataBlob struct {
	cbData uint32
	pbData *byte
}

const secretEntropy = "worklog-ai-api-key-v1"

func aiKeyPath() string {
	return filepath.Join(exeDir(), ".worklog_ai_key.bin")
}

func protectAISecret(secret string) ([]byte, error) {
	if secret == "" {
		return nil, nil
	}
	plain := []byte(secret)
	entropy := []byte(secretEntropy)
	in := secretDataBlob{cbData: uint32(len(plain)), pbData: &plain[0]}
	ent := secretDataBlob{cbData: uint32(len(entropy)), pbData: &entropy[0]}
	var out secretDataBlob
	r, _, callErr := procCryptProtectData.Call(
		uintptr(unsafe.Pointer(&in)), 0, uintptr(unsafe.Pointer(&ent)), 0, 0, 0x1,
		uintptr(unsafe.Pointer(&out)),
	)
	runtime.KeepAlive(plain)
	runtime.KeepAlive(entropy)
	if r == 0 {
		return nil, fmt.Errorf("加密 API 密钥失败：%v", callErr)
	}
	defer procLocalFreeSecret.Call(uintptr(unsafe.Pointer(out.pbData)))
	result := make([]byte, out.cbData)
	copy(result, unsafe.Slice(out.pbData, int(out.cbData)))
	return result, nil
}

func unprotectAISecret(encrypted []byte) (string, error) {
	if len(encrypted) == 0 {
		return "", nil
	}
	entropy := []byte(secretEntropy)
	in := secretDataBlob{cbData: uint32(len(encrypted)), pbData: &encrypted[0]}
	ent := secretDataBlob{cbData: uint32(len(entropy)), pbData: &entropy[0]}
	var out secretDataBlob
	r, _, callErr := procCryptUnprotect.Call(
		uintptr(unsafe.Pointer(&in)), 0, uintptr(unsafe.Pointer(&ent)), 0, 0, 0x1,
		uintptr(unsafe.Pointer(&out)),
	)
	runtime.KeepAlive(encrypted)
	runtime.KeepAlive(entropy)
	if r == 0 {
		return "", fmt.Errorf("解密 API 密钥失败，请在 AI 设置中重新输入：%v", callErr)
	}
	defer procLocalFreeSecret.Call(uintptr(unsafe.Pointer(out.pbData)))
	return string(unsafe.Slice(out.pbData, int(out.cbData))), nil
}

func loadAIAPIKey() (string, error) {
	raw, err := os.ReadFile(aiKeyPath())
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("读取 API 密钥失败：%w", err)
	}
	// 文件头用于识别损坏或误放的其他文件。
	if len(raw) < 8 || binary.LittleEndian.Uint32(raw[:4]) != 0x31494b57 || raw[4] > 1 {
		return "", fmt.Errorf("API 密钥文件损坏，请在 AI 设置中重新输入")
	}
	return unprotectAISecret(raw[8:])
}

func saveAIAPIKey(secret string) error {
	if secret == "" {
		if err := os.Remove(aiKeyPath()); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("清除 API 密钥失败：%w", err)
		}
		return nil
	}
	encrypted, err := protectAISecret(strings.TrimSpace(secret))
	if err != nil {
		return err
	}
	raw := make([]byte, 8, 8+len(encrypted))
	binary.LittleEndian.PutUint32(raw[:4], 0x31494b57)
	raw[4] = 1
	copy(raw[5:8], "AI")
	raw = append(raw, encrypted...)
	tmp := aiKeyPath() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0600); err != nil {
		return fmt.Errorf("保存 API 密钥失败：%w", err)
	}
	if err := os.Rename(tmp, aiKeyPath()); err != nil {
		_ = os.Remove(aiKeyPath())
		if retryErr := os.Rename(tmp, aiKeyPath()); retryErr != nil {
			return fmt.Errorf("保存 API 密钥失败：%w", retryErr)
		}
	}
	return nil
}
