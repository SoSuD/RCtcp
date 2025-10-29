package apiserver

import (
	"RCGOTCP/pkg/requestToTCP"
	"bufio"
	"bytes"
	"context"
	stdtls "crypto/tls"
	"fmt"
	"github.com/gin-gonic/gin"
	utls "github.com/refraction-networking/utls"
	"go.uber.org/zap"
	"golang.org/x/net/http2"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"time"
)

type server struct {
	router *gin.Engine
	logger *zap.Logger
}

func newServer() *server {
	logger, err := zap.NewDevelopment()
	if err != nil {
		panic(err)
	}
	return &server{
		router: gin.Default(),
		logger: logger,
	}
}

func (s *server) configureRouter() {
	s.router.Use(gin.Recovery())
	s.router.Any("/multiTCP", s.multiTCP)
}

type multiTCPReq struct {
	NextUrl string `form:"next_url"`
	Port    string `form:"port"`
	Count   int    `form:"count"`
}

type multiTCPResp struct {
	Response string `json:"response"`
	Err      string `json:"error,omitempty"`
}

func (s *server) multiTCP(c *gin.Context) {
	var tcp multiTCPReq
	if err := c.ShouldBindQuery(&tcp); err != nil {
		s.logger.Warn("failed to parse query", zap.Error(err))
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	u, err := url.Parse(tcp.NextUrl)
	if err != nil {
		s.logger.Warn("failed to parse url", zap.Error(err))
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if u.Scheme == "" {
		u.Scheme = "https"
	}
	s.logger.Info("parsed url", zap.String("url", u.Host))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// сохраним тело для h2 и h1.1
	var rawBody []byte
	if c.Request.Body != nil {
		rawBody, _ = io.ReadAll(c.Request.Body)
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(rawBody))

	// подготовим сырой HTTP/1.1 запрос для split-write
	c.Request.URL.Path = u.Path
	reqBytes, err := requestToTCP.Rtotcp(c.Request, u.Host)
	if err != nil {
		s.logger.Warn("failed to build raw request", zap.Error(err))
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	reqWithoutTail := reqBytes[0 : len(reqBytes)-2]
	reqTail := reqBytes[len(reqBytes)-2:]

	reschan := make(chan multiTCPResp, tcp.Count)
	wgsend := new(sync.WaitGroup)
	wgsend.Add(tcp.Count)
	wgrecv := new(sync.WaitGroup)
	wgrecv.Add(tcp.Count)

	for i := 0; i < tcp.Count; i++ {
		go func() {
			defer wgrecv.Done()

			addr := fmt.Sprintf("%s:%s", u.Hostname(), tcp.Port)
			serverName := u.Hostname()
			if ip := net.ParseIP(serverName); ip != nil {
				serverName = ""
			}

			// ---------- ПЕРВАЯ ПОПЫТКА: HTTP/2 через uTLS с профилем B ----------
			h2tr := &http2.Transport{
				DialTLS: func(network, dialAddr string, _ *stdtls.Config) (net.Conn, error) {
					// используем внешний ctx через замыкание
					d := &net.Dialer{}
					raw, err := d.DialContext(ctx, network, dialAddr)
					if err != nil {
						return nil, err
					}

					// профиль B: PQ-группа первой, ALPN "h2","http/1.1"
					ucfg := &utls.Config{
						ServerName:         serverName,
						InsecureSkipVerify: true,
						NextProtos:         []string{"h2", "http/1.1"},
						CurvePreferences:   []utls.CurveID{utls.X25519MLKEM768, utls.X25519, utls.CurveP256, utls.CurveP384},
					}
					uconn := utls.UClient(raw, ucfg, utls.HelloChrome_131)
					if err := uconn.Handshake(); err != nil {
						// фолбэк без PQ
						_ = uconn.Close()
						_ = raw.Close()

						raw2, derr := d.DialContext(ctx, network, dialAddr)
						if derr != nil {
							return nil, derr
						}
						ucfg2 := &utls.Config{
							ServerName:         serverName,
							InsecureSkipVerify: true,
							NextProtos:         []string{"h2", "http/1.1"},
							CurvePreferences:   []utls.CurveID{utls.X25519, utls.CurveP256, utls.CurveP384},
						}
						uconn2 := utls.UClient(raw2, ucfg2, utls.HelloChrome_120)
						if herr := uconn2.Handshake(); herr != nil {
							_ = uconn2.Close()
							_ = raw2.Close()
							return nil, herr
						}
						if uconn2.ConnectionState().NegotiatedProtocol != "h2" {
							_ = uconn2.Close()
							_ = raw2.Close()
							return nil, fmt.Errorf("alpn: not h2")
						}
						return uconn2, nil
					}
					if uconn.ConnectionState().NegotiatedProtocol != "h2" {
						_ = uconn.Close()
						_ = raw.Close()
						return nil, fmt.Errorf("alpn: not h2")
					}
					return uconn, nil
				},
			}

			// нормализуем *http.Request для h2
			r2 := c.Request.Clone(ctx)
			r2.Body = io.NopCloser(bytes.NewReader(rawBody))
			r2.ContentLength = int64(len(rawBody))
			r2.URL = &url.URL{
				Scheme:   "https",
				Host:     u.Host,
				Path:     u.Path,
				RawPath:  u.RawPath,
				RawQuery: u.RawQuery,
			}
			r2.Host = u.Host
			r2.RequestURI = ""

			//удалим connection-specific заголовки (h2 запрещает их)
			for _, h := range []string{"Connection", "Proxy-Connection", "Keep-Alive", "Transfer-Encoding", "Upgrade"} {
				r2.Header.Del(h)
			}
			r2.Header.Del("Host")

			if resp, err := h2tr.RoundTrip(r2); err == nil {
				defer resp.Body.Close()
				body, berr := io.ReadAll(resp.Body)
				if berr != nil {
					s.logger.Error("read h2 body failed", zap.Error(berr))
					reschan <- multiTCPResp{Err: berr.Error()}
					wgsend.Done()
					return
				}
				reschan <- multiTCPResp{Response: string(body)}
				wgsend.Done()
				return
			} else {
				s.logger.Debug("fallback to http/1.1", zap.Error(err))
			}

			// ---------- ФОЛБЭК: HTTP/1.1 через uTLS + split-write ----------
			dialer := &net.Dialer{}
			raw, err := dialer.DialContext(ctx, "tcp", addr)
			if err != nil {
				s.logger.Error("failed to connect", zap.Error(err))
				reschan <- multiTCPResp{Err: err.Error()}
				wgsend.Done()
				return
			}

			cfg := &utls.Config{
				ServerName:         serverName,
				InsecureSkipVerify: true,
				NextProtos:         []string{"http/1.1"},
				CurvePreferences:   []utls.CurveID{utls.X25519, utls.CurveP256, utls.CurveP384},
			}
			tlsConn := utls.UClient(raw, cfg, utls.HelloChrome_120)
			if err := tlsConn.Handshake(); err != nil {
				_ = tlsConn.Close()
				_ = raw.Close()
				s.logger.Error("failed to tls handshake", zap.Error(err))
				reschan <- multiTCPResp{Err: err.Error()}
				wgsend.Done()
				return
			}
			defer func() { _ = tlsConn.Close(); _ = raw.Close() }()

			if _, err := tlsConn.Write([]byte(reqWithoutTail)); err != nil {
				s.logger.Error("failed to send request part 1", zap.Error(err))
				reschan <- multiTCPResp{Err: err.Error()}
				wgsend.Done()
				return
			}
			s.logger.Debug("sent request part 1")
			wgsend.Done()
			wgsend.Wait()

			if _, err := tlsConn.Write([]byte(reqTail)); err != nil {
				s.logger.Error("failed to send request part 2", zap.Error(err))
				reschan <- multiTCPResp{Err: err.Error()}
				return
			}
			runtime.Gosched()
			s.logger.Debug("sent request part 2")

			br := bufio.NewReader(tlsConn)
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				s.logger.Error("failed to read response", zap.Error(err))
				reschan <- multiTCPResp{Err: err.Error()}
				return
			}
			defer resp.Body.Close()

			body, err := io.ReadAll(resp.Body)
			if err != nil {
				s.logger.Error("failed to read response body", zap.Error(err))
				reschan <- multiTCPResp{Err: err.Error()}
				return
			}
			reschan <- multiTCPResp{Response: string(body)}
		}()
	}

	wgrecv.Wait()
	close(reschan)

	responses := make([]multiTCPResp, 0, tcp.Count)
	for r := range reschan {
		responses = append(responses, r)
	}
	c.JSON(200, gin.H{"responses": responses})
}

func headersString(h http.Header) string {
	var b strings.Builder
	for k, v := range h {
		fmt.Fprintf(&b, "%s: %s\n", k, strings.Join(v, ","))
	}
	return b.String()
}
