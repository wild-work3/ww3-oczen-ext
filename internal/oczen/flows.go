// flows.go 登录流程的落盘状态（call 形态下一个 invoke 一个进程，
// auth.begin / auth.status / auth.finish 分属不同进程，状态必须过盘）。
package oczen

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// Flow 是一次登录流程的状态快照。
type Flow struct {
	ID        string    `json:"id"`
	Method    string    `json:"method"`
	State     string    `json:"state"` // authflow.State 的字面量
	Hint      string    `json:"hint,omitempty"`
	ErrorKind string    `json:"error_kind,omitempty"`
	ErrorMsg  string    `json:"error_msg,omitempty"`
	Account   *FlowAcct `json:"account,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// FlowAcct 是登录成功后上报的账号事实（**绝不含凭据**）。
type FlowAcct struct {
	UID       string `json:"uid"`
	Nickname  string `json:"nickname,omitempty"`
	ChannelID string `json:"channel_id,omitempty"`
	Region    string `json:"region,omitempty"`
	ExpiresAt string `json:"expires_at,omitempty"`
	LoginKind string `json:"login_kind,omitempty"`
	AuthFile  string `json:"auth_file,omitempty"`
}

// FlowTTL 是流程状态的最长存活时间（超时按 expired 处理）。
const FlowTTL = 30 * time.Minute

// FlowStore 管理 <data>/auths/flows 下的流程文件。
type FlowStore struct {
	Dir string
}

// NewFlowStore 在 dataDir 下创建流程目录视图。
func NewFlowStore(dataDir string) *FlowStore {
	return &FlowStore{Dir: filepath.Join(dataDir, "auths", "flows")}
}

func (s *FlowStore) path(id string) string {
	if id == "" {
		return ""
	}
	return filepath.Join(s.Dir, sanitizeName(id)+".json")
}

// Save 原子写入流程状态。
func (s *FlowStore) Save(f *Flow) error {
	if f == nil || f.ID == "" {
		return os.ErrInvalid
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	f.UpdatedAt = time.Now()
	if f.CreatedAt.IsZero() {
		f.CreatedAt = f.UpdatedAt
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	p := s.path(f.ID)
	tmp, err := os.CreateTemp(s.Dir, "."+sanitizeName(f.ID)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, p)
}

// Load 读取流程状态；不存在或已超时返回 (nil, nil)。
func (s *FlowStore) Load(id string) (*Flow, error) {
	p := s.path(id)
	if p == "" {
		return nil, os.ErrNotExist
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var f Flow
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	if time.Since(f.CreatedAt) > FlowTTL {
		return nil, os.ErrNotExist
	}
	return &f, nil
}

// Delete 删除流程状态。
func (s *FlowStore) Delete(id string) error {
	p := s.path(id)
	if p == "" {
		return nil
	}
	err := os.Remove(p)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
