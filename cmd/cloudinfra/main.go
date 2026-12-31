// Command cloudinfra runs the data service.
//
//	cloudinfra            서버를 띄운다
//	cloudinfra version    프로그램의 버전을 보여 준다
//	cloudinfra operator   운영자 계정을 만들거나 그 비밀번호를 다시 정한다 (서버가 도는 기기에서)
//	cloudinfra promote    이중화에서 이 기기의 노드를 주 노드로 올린다 (주 노드가 죽었는데 스스로 이어받지 않았을 때)
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jeongSeungha/cloudinfra/internal/cluster"
	"github.com/jeongSeungha/cloudinfra/internal/config"
	"github.com/jeongSeungha/cloudinfra/internal/ownca"
	"github.com/jeongSeungha/cloudinfra/internal/redundancy/pair"
	"github.com/jeongSeungha/cloudinfra/internal/server"
	"github.com/jeongSeungha/cloudinfra/internal/version"
)

func main() {
	cfg := config.FromEnv()
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "-version", "--version":
			fmt.Println(version.String())
			os.Exit(0)
		case "promote":
			os.Exit(promote(cfg))
		case "operator":
			os.Exit(operator(cfg, os.Args[2:]))
		case "tls":
			os.Exit(makeTLS(cfg, os.Args[2:]))
		default:
			fmt.Fprintf(os.Stderr, "모르는 명령입니다: %s\n", os.Args[1])
			os.Exit(2)
		}
	}
	opt := server.Options{
		DataDir: cfg.DataDir, InviteCode: cfg.InviteCode, TrustProxy: cfg.TrustProxy, Admins: cfg.Admins, Limits: config.DefaultLimits(),
		MariaDSN: cfg.MariaDSN, MariaDataDir: cfg.MariaDataDir, Engine: cfg.Engine,
		MariaPort: cfg.MariaPort, MariaBin: cfg.MariaBin, MariaHost: cfg.MariaHost,
		MariaRelayAddr: cfg.RelayAddr, MariaRelayHost: cfg.RelayHost,
		MariaTLSCert: cfg.MariaTLSCert, MariaTLSKey: cfg.MariaTLSKey, MariaTLSCA: cfg.MariaTLSCA,
		Cluster:       cluster.Config{Name: cfg.NodeName, PeerURL: cfg.PeerURL, ClientURL: cfg.ClientURL, Members: cfg.Members, APIURL: cfg.APIURL},
		ClusterSecret: cfg.ClusterSecret,
	}
	// 노드가 2개면 이중화, 1개나 3개 이상이면 지금까지처럼 과반수로 돈다.
	var handler http.Handler
	var closer interface{ Close() error }
	var broken <-chan struct{} // 이중화에서는 Pair가 스스로 다시 띄우므로 비어 있다
	if cfg.Pair() {
		log.Printf("노드 %s: 이중화로 띄웁니다 (다른 노드: %s)", cfg.NodeName, cfg.PairNodeURL)
		p, err := server.NewPair(opt, server.PairOptions{
			PeerURL: cfg.PairNodeURL, Hotline: cfg.PairHotline, HotlinePort: cfg.PairHotlinePort, Witness: cfg.PairWitness,
			FailAfter: time.Duration(cfg.PairFailAfter) * time.Second, Manual: cfg.PairManual,
		})
		if err != nil {
			log.Fatal(err)
		}
		handler, closer = p, p
	} else {
		log.Printf("노드 %s: 다른 노드와 묶이기를 기다립니다…", cfg.NodeName)
		app, err := server.New(opt)
		if err != nil {
			log.Fatal(err)
		}
		handler, closer, broken = app, app, app.Broken()
	}
	srv := &http.Server{Addr: cfg.Addr, Handler: handler, ReadHeaderTimeout: 20 * time.Second, IdleTimeout: 2 * time.Minute}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		select {
		case <-ctx.Done():
		case <-broken:
			log.Print("끊긴 포트를 다시 열려고 끝냅니다. 서비스 관리자(runit, systemd)가 다시 띄웁니다.")
		}
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()

	log.Printf("cloudinfra %s 노드 %s → http://%s  (data: %s)", version.String(), cfg.NodeName, cfg.Addr, cfg.DataDir)
	if cfg.InviteCode == "" {
		log.Print("INVITE_CODE가 없어 가입을 받지 않습니다.")
	}
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	if err := closer.Close(); err != nil {
		log.Print(err)
	}
	select {
	case <-broken:
		os.Exit(1)
	default:
	}
}

// promote는 이 기기에서 돌고 있는 서버에게 주 노드로 올라가라고 한다. 서버와 같은 환경 변수로 실행한다.
// makeTLS는 자체 인증 기관과 서버 인증서를 DATA_DIR/tls에 만든다. 도메인이 없어 공인 인증서를 받을 수 없을 때 쓴다.
// 다시 부르면 같은 인증 기관으로 서버 인증서만 새로 만든다 (주소가 바뀌었거나 끝나갈 때).
func makeTLS(cfg config.Config, names []string) int {
	dir, err := filepath.Abs(filepath.Join(cfg.DataDir, "tls"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if len(names) == 0 {
		fmt.Fprintln(os.Stderr, "쓰는 법: cloudinfra tls <주소>...\n주소는 사용자가 접속할 때 쓰는 IP나 이름입니다. 여러 개를 줄 수 있습니다 (공인 IP, 내부망 IP 등).")
		return 2
	}
	madeCA, err := ownca.Issue(dir, names, time.Now())
	if err != nil {
		fmt.Fprintln(os.Stderr, "인증서를 만들지 못했습니다:", err)
		return 1
	}
	end, _ := ownca.Expiry(dir)
	if madeCA {
		fmt.Println("인증 기관을 새로 만들었습니다. 접속하는 쪽에 ca.pem을 넣어야 합니다.")
	} else {
		fmt.Println("있던 인증 기관으로 서버 인증서를 새로 만들었습니다. 접속하는 쪽의 ca.pem은 그대로 씁니다.")
	}
	fmt.Printf("서버 인증서: %s (%s까지)\n", strings.Join(names, ", "), end.Format("2006-01-02"))
	fmt.Println("서버를 띄울 때 아래 값을 줍니다. 이미 주고 띄웠다면 다시 띄우지 않아도 새 인증서를 읽습니다.")
	fmt.Println("  MARIADB_TLS_CERT=" + filepath.Join(dir, ownca.CertFile))
	fmt.Println("  MARIADB_TLS_KEY=" + filepath.Join(dir, ownca.KeyFile))
	fmt.Println("  MARIADB_TLS_CA=" + filepath.Join(dir, ownca.CAFile))
	return 0
}

// operator는 이 기기에서 돌고 있는 서버에 운영자 계정을 만든다. 이미 있으면 비밀번호를 다시 정한다.
// 서버와 같은 환경 변수(DATA_DIR, HOST, PORT, ADMIN_NAMES)로 실행한다. 비밀번호는 터미널에서 묻는다.
func operator(cfg config.Config, args []string) int {
	var names []string
	for _, n := range strings.Split(cfg.Admins, ",") {
		if n = strings.TrimSpace(n); n != "" {
			names = append(names, n)
		}
	}
	name := ""
	switch {
	case len(args) == 1:
		name = args[0]
	case len(args) == 0 && len(names) == 1:
		name = names[0]
	default:
		fmt.Fprintln(os.Stderr, "쓰는 법: cloudinfra operator <이름>\n이름은 ADMIN_NAMES에 적은 운영자의 이름입니다 (대소문자를 가립니다). ADMIN_NAMES에 이름이 하나뿐이면 생략할 수 있습니다.")
		return 2
	}
	raw, err := os.ReadFile(filepath.Join(cfg.DataDir, server.LocalTokenFile))
	if err != nil {
		fmt.Fprintf(os.Stderr, "서버의 데이터 폴더(%s)에서 명령용 파일을 읽지 못했습니다. 서버가 떠 있는지, 서버와 같은 DATA_DIR로 실행했는지 확인하세요: %v\n", cfg.DataDir, err)
		return 1
	}
	password, err := askPassword("운영자 " + name + "의 비밀번호 (8자 이상): ")
	if err == nil {
		var again string
		if again, err = askPassword("한 번 더: "); err == nil && again != password {
			err = errors.New("두 번 넣은 비밀번호가 다릅니다")
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	body, _ := json.Marshal(map[string]string{"name": name, "password": password})
	req, _ := http.NewRequest("POST", "http://"+cfg.Addr+server.LocalOperatorPath, bytes.NewReader(body))
	req.Header.Set(server.LocalTokenHeader, strings.TrimSpace(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	res, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "이 기기의 서버(%s)에 닿지 않습니다: %v\n", cfg.Addr, err)
		return 1
	}
	defer res.Body.Close()
	var out struct {
		Created bool
		Error   struct{ Message string }
	}
	_ = json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&out)
	switch {
	case res.StatusCode == 201:
		fmt.Printf("운영자 계정 %s을(를) 만들었습니다. 웹 화면에서 이 이름과 비밀번호로 로그인합니다.\n", name)
	case res.StatusCode == 200:
		fmt.Printf("운영자 계정 %s의 비밀번호를 다시 정했습니다. 그 계정의 로그인은 모두 풀렸습니다.\n", name)
	case out.Error.Message != "":
		fmt.Fprintln(os.Stderr, out.Error.Message)
		return 1
	default:
		fmt.Fprintf(os.Stderr, "거절됐습니다: %s (서버가 방금 다시 떴으면 한 번 더 해 보세요)\n", res.Status)
		return 1
	}
	return 0
}

// askPassword는 터미널에서 비밀번호를 묻는다. 넣는 글자를 화면에 보이지 않게 한다 (stty).
// 터미널이 아니면(파이프) 한 줄을 그대로 읽는다.
func askPassword(prompt string) (string, error) {
	if info, err := os.Stdin.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
		fmt.Fprint(os.Stderr, prompt)
		off := exec.Command("stty", "-echo")
		off.Stdin = os.Stdin
		if off.Run() == nil {
			defer func() {
				on := exec.Command("stty", "echo")
				on.Stdin = os.Stdin
				_ = on.Run()
				fmt.Fprintln(os.Stderr)
			}()
		}
	}
	line, err := stdin.ReadString('\n')
	if err != nil && line == "" {
		return "", errors.New("비밀번호를 읽지 못했습니다")
	}
	return strings.TrimRight(line, "\r\n"), nil
}

var stdin = bufio.NewReader(os.Stdin)

func promote(cfg config.Config) int {
	if !cfg.Pair() || cfg.ClusterSecret == "" {
		fmt.Fprintln(os.Stderr, "이중화로 띄운 노드에서만 쓸 수 있습니다 (CLUSTER에 노드 2개, CLUSTER_SECRET).")
		return 2
	}
	req, _ := http.NewRequest("POST", "http://"+cfg.Addr+"/internal/pair/promote", nil)
	req.Header.Set(pair.HopHeader, cfg.ClusterSecret)
	res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "이 기기의 서버(%s)에 닿지 않습니다: %v\n", cfg.Addr, err)
		return 1
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
	if res.StatusCode != 202 {
		fmt.Fprintf(os.Stderr, "거절됐습니다: %s %s\n", res.Status, body)
		return 1
	}
	fmt.Println("승격을 시작했습니다. 다른 노드가 정말 꺼져 있는지 확인하세요. 진행은 서버의 로그에 나옵니다.")
	return 0
}
