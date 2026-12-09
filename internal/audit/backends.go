package audit

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// ---------------- Secrets of the hub's namespace ----------------

const (
	typeLabel = "capi-dashboard.io/secret-type"
	dayLabel  = "capi-dashboard.io/audit-day"
	dataKey   = "entries.jsonl"
	// A Secret holds at most 1 MiB: a day that grows past this goes on in another part.
	partLimit = 900 << 10
)

// SecretStore keeps the journal in Secrets "capi-dashboard-audit-<day>[-<part>]" of the hub's namespace (the hub
// already reads and writes its Secrets there; Secrets rather than ConfigMaps keep the journal out of reach of
// those who may only read ConfigMaps).
type SecretStore struct {
	Client    kubernetes.Interface
	Namespace string
}

func secretName(day string, part int) string {
	if part <= 1 {
		return "capi-dashboard-audit-" + day
	}
	return fmt.Sprintf("capi-dashboard-audit-%s-%d", day, part)
}

func partOf(name, day string) int {
	rest := strings.TrimPrefix(name, secretName(day, 1))
	if rest == "" {
		return 1
	}
	n, _ := strconv.Atoi(strings.TrimPrefix(rest, "-"))
	return n
}

func (s *SecretStore) list(ctx context.Context, selector string) ([]corev1.Secret, error) {
	l, err := s.Client.CoreV1().Secrets(s.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, err
	}
	return l.Items, nil
}

func (s *SecretStore) Append(ctx context.Context, entries []Entry) error {
	days, groups := byDay(entries)
	for _, day := range days {
		if err := s.appendDay(ctx, day, encode(groups[day])); err != nil {
			return err
		}
	}
	return nil
}

func (s *SecretStore) appendDay(ctx context.Context, day string, data []byte) error {
	for attempt := 0; ; attempt++ {
		parts, err := s.list(ctx, typeLabel+"=audit,"+dayLabel+"="+day)
		if err != nil {
			return err
		}
		var last *corev1.Secret
		for i := range parts {
			if last == nil || partOf(parts[i].Name, day) > partOf(last.Name, day) {
				last = &parts[i]
			}
		}
		if last != nil && len(last.Data[dataKey])+len(data) <= partLimit {
			last.Data[dataKey] = append(last.Data[dataKey], data...)
			_, err = s.Client.CoreV1().Secrets(s.Namespace).Update(ctx, last, metav1.UpdateOptions{})
		} else {
			part := 1
			if last != nil {
				part = partOf(last.Name, day) + 1
			}
			_, err = s.Client.CoreV1().Secrets(s.Namespace).Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: secretName(day, part), Namespace: s.Namespace,
					Labels: map[string]string{typeLabel: "audit", dayLabel: day, "app.kubernetes.io/name": "capi-dashboard"}},
				Data: map[string][]byte{dataKey: data},
			}, metav1.CreateOptions{})
		}
		if (apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)) && attempt < 3 {
			continue
		}
		return err
	}
}

func (s *SecretStore) Load(ctx context.Context, max int) ([]Entry, error) {
	all, err := s.list(ctx, typeLabel+"=audit")
	if err != nil {
		return nil, err
	}
	// Newest part first.
	sort.Slice(all, func(i, k int) bool {
		di, dk := all[i].Labels[dayLabel], all[k].Labels[dayLabel]
		if di != dk {
			return di > dk
		}
		return partOf(all[i].Name, di) > partOf(all[k].Name, dk)
	})
	var chunks [][]Entry
	n := 0
	for _, sec := range all {
		if n >= max {
			break
		}
		e := decode(sec.Data[dataKey])
		chunks = append(chunks, e)
		n += len(e)
	}
	return newest(chunks, max), nil
}

func (s *SecretStore) Prune(ctx context.Context, day string) error {
	all, err := s.list(ctx, typeLabel+"=audit")
	if err != nil {
		return err
	}
	for _, sec := range all {
		if d := sec.Labels[dayLabel]; d != "" && d < day {
			if err := s.Client.CoreV1().Secrets(s.Namespace).Delete(ctx, sec.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
	}
	return nil
}

// newest joins chunks given newest first (each in time order) and keeps the last max entries, oldest first.
func newest(chunks [][]Entry, max int) []Entry {
	var out []Entry
	for i := len(chunks) - 1; i >= 0; i-- {
		out = append(out, chunks[i]...)
	}
	if len(out) > max {
		out = out[len(out)-max:]
	}
	return out
}

// ---------------- files (outside a cluster) ----------------

// FileStore keeps the journal in Dir/<day>.jsonl.
type FileStore struct{ Dir string }

func (f *FileStore) Append(_ context.Context, entries []Entry) error {
	if err := os.MkdirAll(f.Dir, 0o700); err != nil {
		return err
	}
	days, groups := byDay(entries)
	for _, day := range days {
		file, err := os.OpenFile(filepath.Join(f.Dir, day+".jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, err = file.Write(encode(groups[day]))
		if cerr := file.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (f *FileStore) days() ([]string, error) {
	names, err := filepath.Glob(filepath.Join(f.Dir, "*.jsonl"))
	if err != nil {
		return nil, err
	}
	var days []string
	for _, n := range names {
		days = append(days, strings.TrimSuffix(filepath.Base(n), ".jsonl"))
	}
	sort.Sort(sort.Reverse(sort.StringSlice(days)))
	return days, nil
}

func (f *FileStore) Load(_ context.Context, max int) ([]Entry, error) {
	days, err := f.days()
	if err != nil {
		return nil, err
	}
	var chunks [][]Entry
	n := 0
	for _, d := range days {
		if n >= max {
			break
		}
		b, err := os.ReadFile(filepath.Join(f.Dir, d+".jsonl"))
		if err != nil {
			return nil, err
		}
		e := decode(b)
		chunks = append(chunks, e)
		n += len(e)
	}
	return newest(chunks, max), nil
}

func (f *FileStore) Prune(_ context.Context, day string) error {
	days, err := f.days()
	if err != nil {
		return err
	}
	for _, d := range days {
		if d < day {
			if err := os.Remove(filepath.Join(f.Dir, d+".jsonl")); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	return nil
}
