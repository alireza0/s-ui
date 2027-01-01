package util

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/util/common"
)

func GetOutbound(uri string, i int) (*map[string]interface{}, string, error) {
	u, err := url.Parse(uri)
	if err == nil {
		switch u.Scheme {
		case "vmess":
			// Standard base64 has "/" in its alphabet, which ends the host of a URL
			return vmess(u.Host+strings.TrimSuffix(u.Path, "/"), i)
		case "vless":
			return vless(u, i)
		case "trojan":
			return trojan(u, i)
		case "hy", "hysteria":
			return hy(u, i)
		case "hy2", "hysteria2":
			return hy2(u, i)
		case "anytls":
			return anytls(u, i)
		case "tuic":
			return tuic(u, i)
		case "ss", "shadowsocks":
			return ss(u, i)
		case "http", "https", "socks", "socks5":
			return parseProxyLink(u, i)
		case "naive+https", "naive+quic", "http2":
			return parseNaiveLink(u, i)
		}
	}
	return nil, "", common.NewError("Unsupported link format")
}

func parseProxyLink(u *url.URL, i int) (*map[string]interface{}, string, error) {
	host := u.Hostname()
	port, err := strconv.Atoi(u.Port())
	if host == "" || err != nil || port < 1 || port > 65535 || u.Path != "" {
		return nil, "", common.NewError("Invalid proxy link")
	}
	tag := u.Fragment
	if tag == "" {
		tag = net.JoinHostPort(host, u.Port())
	}
	if i > 0 {
		tag = fmt.Sprintf("%d.%s", i, tag)
	}
	var username, password string
	if u.User != nil {
		username = u.User.Username()
		password, _ = u.User.Password()
	}
	outbound := map[string]interface{}{
		"type":        "http",
		"tag":         tag,
		"server":      host,
		"server_port": port,
		"username":    username,
		"password":    password,
	}
	switch u.Scheme {
	case "https":
		query := u.Query()
		outbound["tls"] = getTls("tls", &query)
	case "socks", "socks5":
		outbound["type"] = "socks"
		outbound["version"] = "5"
	}
	return &outbound, tag, nil
}

func vmess(data string, i int) (*map[string]interface{}, string, error) {
	dataByte, err := B64StrToByte(data)
	if err != nil {
		return nil, "", err
	}
	var dataJson map[string]interface{}
	err = json.Unmarshal(dataByte, &dataJson)
	if err != nil {
		return nil, "", err
	}
	transport := map[string]interface{}{}
	tp_net, _ := dataJson["net"].(string)
	tp_type, _ := dataJson["type"].(string)
	tp_host, _ := dataJson["host"].(string)
	tp_path, _ := dataJson["path"].(string)
	switch strings.ToLower(tp_net) {
	case "tcp", "":
		if tp_type == "http" {
			transport["type"] = tp_type
			if len(tp_host) > 0 {
				transport["host"] = strings.Split(tp_host, ",")
			}
			transport["path"] = tp_path
		}
	case "http", "h2":
		transport["type"] = "http"
		if len(tp_host) > 0 {
			transport["host"] = strings.Split(tp_host, ",")
		}
		transport["path"] = tp_path
	case "ws":
		transport["type"] = tp_net
		transport["path"] = tp_path
		transport["early_data_header_name"] = "Sec-WebSocket-Protocol"
		if len(tp_host) > 0 {
			transport["headers"] = map[string]interface{}{
				"Host": tp_host,
			}
		}
	case "quic":
		transport["type"] = tp_net
	case "grpc":
		transport["type"] = tp_net
		transport["service_name"] = tp_path
	case "httpupgrade":
		transport["type"] = tp_net
		transport["path"] = tp_path
		transport["host"] = tp_host
	default:
		return nil, "", common.NewError("Invalid vmess")
	}
	port, err := vmessPort(dataJson["port"])
	if err != nil {
		return nil, "", err
	}
	tls := map[string]interface{}{}
	vmess_tls, _ := dataJson["tls"].(string)
	if vmess_tls == "tls" {
		tls["enabled"] = true
		tls_sni, _ := dataJson["sni"].(string)
		tls_alpn, _ := dataJson["alpn"].(string)
		// Read the value, not the presence of the key: false, 0 and "" keep verification on
		tls_insecure := false
		switch allow_insecure := dataJson["allowInsecure"].(type) {
		case bool:
			tls_insecure = allow_insecure
		case float64:
			tls_insecure = allow_insecure == 1
		case string:
			tls_insecure = allow_insecure == "1" || allow_insecure == "true"
		}
		tls_pin, _ := dataJson["pcs"].(string)
		tls_fp, _ := dataJson["fp"].(string)
		if len(tls_sni) > 0 {
			tls["server_name"] = tls_sni
		}
		if len(tls_alpn) > 0 {
			tls["alpn"] = strings.Split(tls_alpn, ",")
		}
		// Same rule as getTls: a pinned link must not end up trusting anyone
		if tls_insecure && len(tls_pin) == 0 {
			tls["insecure"] = true
		}
		if len(tls_fp) > 0 {
			tls["utls"] = map[string]interface{}{
				"enabled":     true,
				"fingerprint": tls_fp,
			}
		}
	}
	tag, _ := dataJson["ps"].(string)
	if i > 0 {
		tag = fmt.Sprintf("%d.%s", i, tag)
	}
	alter_id := 0
	if aid, ok := dataJson["aid"].(float64); ok {
		alter_id = int(aid)
	}
	vmess := map[string]interface{}{
		"type":        "vmess",
		"tag":         tag,
		"server":      dataJson["add"],
		"server_port": port,
		"uuid":        dataJson["id"],
		"security":    "auto",
		"alter_id":    alter_id,
		"tls":         tls,
		"transport":   transport,
	}
	return &vmess, tag, err
}

// vmessPort returns the port of a vmess link the way sing-box takes it. Many
// links, those of vmessLink included, write it as a string. Anything but a
// whole number from 1 to 65535 makes the link invalid, since a single bad
// server_port makes sing-box refuse the whole config.
func vmessPort(value interface{}) (int, error) {
	var port int
	switch v := value.(type) {
	case float64:
		// Checked before converting: out of int's range the result is undefined.
		if v >= 1 && v <= 65535 && v == math.Trunc(v) {
			port = int(v)
		}
	case string:
		port, _ = strconv.Atoi(strings.TrimSpace(v))
	}
	if port < 1 || port > 65535 {
		return 0, common.NewError("Invalid vmess port")
	}
	return port, nil
}

// linkHostPort returns the server and port of a link's address, whose port is
// optional. An empty server or a port outside 1-65535 makes the link invalid,
// since either one makes sing-box refuse the whole config.
func linkHostPort(address string, defaultPort int) (string, int, error) {
	u := url.URL{Host: address}
	host, port := u.Hostname(), defaultPort
	// An IPv6 address without brackets is ambiguous: its end may be a port.
	if host == "" || strings.Contains(host, ":") && !strings.HasPrefix(address, "["+host+"]") {
		return "", 0, common.NewError("Invalid link host")
	}
	if text := u.Port(); text != "" {
		port, _ = strconv.Atoi(text)
	}
	if port < 1 || port > 65535 {
		return "", 0, common.NewError("Invalid link port")
	}
	return host, port, nil
}

func vless(u *url.URL, i int) (*map[string]interface{}, string, error) {
	query, _ := url.ParseQuery(u.RawQuery)
	security := query.Get("security")
	defaultPort := 80
	if security == "tls" || security == "reality" {
		defaultPort = 443
	}
	host, port, err := linkHostPort(u.Host, defaultPort)
	if err != nil {
		return nil, "", err
	}
	tp_type := query.Get("type")
	tag := u.Fragment
	if i > 0 {
		tag = fmt.Sprintf("%d.%s", i, u.Fragment)
	}
	vless := map[string]interface{}{
		"type":        "vless",
		"tag":         tag,
		"server":      host,
		"server_port": port,
		"uuid":        u.User.Username(),
		"flow":        query.Get("flow"),
		"tls":         getTls(security, &query),
		"transport":   getTransport(tp_type, &query),
	}
	return &vless, tag, nil
}

func trojan(u *url.URL, i int) (*map[string]interface{}, string, error) {
	query, _ := url.ParseQuery(u.RawQuery)
	// Unlike vless, trojan is defined over TLS: a link that names no security means TLS.
	security := query.Get("security")
	if len(security) == 0 {
		security = "tls"
	}
	defaultPort := 80
	if security == "tls" || security == "reality" {
		defaultPort = 443
	}
	host, port, err := linkHostPort(u.Host, defaultPort)
	if err != nil {
		return nil, "", err
	}
	tp_type := query.Get("type")
	tag := u.Fragment
	if i > 0 {
		tag = fmt.Sprintf("%d.%s", i, u.Fragment)
	}
	trojan := map[string]interface{}{
		"type":        "trojan",
		"tag":         tag,
		"server":      host,
		"server_port": port,
		"password":    linkAuth(u),
		"tls":         getTls(security, &query),
		"transport":   getTransport(tp_type, &query),
	}
	return &trojan, tag, nil
}

func hy(u *url.URL, i int) (*map[string]interface{}, string, error) {
	query, _ := url.ParseQuery(u.RawQuery)
	host, port, err := linkHostPort(u.Host, 443)
	if err != nil {
		return nil, "", err
	}

	security := query.Get("security")
	if len(security) == 0 {
		security = "tls"
	}

	tag := u.Fragment
	if i > 0 {
		tag = fmt.Sprintf("%d.%s", i, u.Fragment)
	}
	hy := map[string]interface{}{
		"type":        "hysteria",
		"tag":         tag,
		"server":      host,
		"server_port": port,
		"obfs":        query.Get("obfsParam"),
		"auth_str":    query.Get("auth"),
		"tls":         getTls(security, &query),
	}
	down, _ := strconv.Atoi(query.Get("downmbps"))
	up, _ := strconv.Atoi(query.Get("upmbps"))
	recv_window_conn, _ := strconv.Atoi(query.Get("recv_window_conn"))
	recv_window, _ := strconv.Atoi(query.Get("recv_window"))
	if down > 0 {
		hy["down_mbps"] = down
	}
	if up > 0 {
		hy["up_mbps"] = up
	}
	if recv_window_conn > 0 {
		hy["recv_window_conn"] = recv_window_conn
	}
	if recv_window > 0 {
		hy["recv_window"] = recv_window
	}
	return &hy, tag, nil
}

func hy2(u *url.URL, i int) (*map[string]interface{}, string, error) {
	query, _ := url.ParseQuery(u.RawQuery)
	host, port, err := linkHostPort(u.Host, 443)
	if err != nil {
		return nil, "", err
	}

	security := query.Get("security")
	if len(security) == 0 {
		security = "tls"
	}

	tag := u.Fragment
	if i > 0 {
		tag = fmt.Sprintf("%d.%s", i, u.Fragment)
	}
	hy2 := map[string]interface{}{
		"type":        "hysteria2",
		"tag":         tag,
		"server":      host,
		"server_port": port,
		"password":    linkAuth(u),
		"tls":         getTls(security, &query),
	}
	down, _ := strconv.Atoi(query.Get("downmbps"))
	up, _ := strconv.Atoi(query.Get("upmbps"))
	obfs := query.Get("obfs")
	mport := strings.ReplaceAll(query.Get("mport"), "-", ":")
	fastopen := query.Get("fastopen")
	if down > 0 {
		hy2["down_mbps"] = down
	}
	if up > 0 {
		hy2["up_mbps"] = up
	}
	if obfs == "salamander" || obfs == "gecko" {
		settings := map[string]interface{}{
			"type":     obfs,
			"password": query.Get("obfs-password"),
		}
		hy2["obfs"] = settings
		if obfs == "gecko" {
			minSize, maxSize := 512, 1200
			if raw := query.Get("obfs-min-packet-size"); raw != "" {
				size, err := strconv.Atoi(raw)
				if err != nil {
					return nil, "", common.NewError("Invalid Gecko minimum packet size")
				}
				if size != 0 {
					minSize = size
					settings["min_packet_size"] = size
				}
			}
			if raw := query.Get("obfs-max-packet-size"); raw != "" {
				size, err := strconv.Atoi(raw)
				if err != nil {
					return nil, "", common.NewError("Invalid Gecko maximum packet size")
				}
				if size != 0 {
					maxSize = size
					settings["max_packet_size"] = size
				}
			}
			if minSize < 1 || minSize > maxSize || maxSize > 2048 {
				return nil, "", common.NewError("Invalid Gecko packet size range")
			}
		}
	}
	switch profile := query.Get("bbr-profile"); profile {
	case "standard", "conservative", "aggressive":
		hy2["bbr_profile"] = profile
	}
	if len(mport) > 0 {
		hy2["server_ports"] = strings.Split(mport, ",")
	}
	if fastopen == "1" || fastopen == "true" {
		hy2["fastopen"] = true
	}
	return &hy2, tag, nil
}

func anytls(u *url.URL, i int) (*map[string]interface{}, string, error) {
	query, _ := url.ParseQuery(u.RawQuery)
	host, port, err := linkHostPort(u.Host, 443)
	if err != nil {
		return nil, "", err
	}

	security := query.Get("security")
	if len(security) == 0 {
		security = "tls"
	}

	tag := u.Fragment
	if i > 0 {
		tag = fmt.Sprintf("%d.%s", i, u.Fragment)
	}
	anytls := map[string]interface{}{
		"type":        "anytls",
		"tag":         tag,
		"server":      host,
		"server_port": port,
		"password":    linkAuth(u),
		"tls":         getTls(security, &query),
	}
	return &anytls, tag, nil
}

func tuic(u *url.URL, i int) (*map[string]interface{}, string, error) {
	query, _ := url.ParseQuery(u.RawQuery)
	host, port, err := linkHostPort(u.Host, 443)
	if err != nil {
		return nil, "", err
	}

	security := query.Get("security")
	if len(security) == 0 {
		security = "tls"
	}

	tag := u.Fragment
	if i > 0 {
		tag = fmt.Sprintf("%d.%s", i, u.Fragment)
	}
	password, _ := u.User.Password()
	tuic := map[string]interface{}{
		"type":               "tuic",
		"tag":                tag,
		"server":             host,
		"server_port":        port,
		"uuid":               u.User.Username(),
		"password":           password,
		"congestion_control": query.Get("congestion_control"),
		"udp_relay_mode":     query.Get("udp_relay_mode"),
		"tls":                getTls(security, &query),
	}
	return &tuic, tag, nil
}

func ss(u *url.URL, i int) (*map[string]interface{}, string, error) {
	if u.User == nil {
		decoded, err := decodeBase64(u.Host + strings.TrimSuffix(u.Path, "/"))
		if err != nil {
			return nil, "", common.NewError("Unsupported shadowsocks")
		}
		idx := strings.LastIndex(string(decoded), "@")
		if idx == -1 {
			return nil, "", common.NewError("Unsupported shadowsocks")
		}
		legacy := *u
		legacy.User = url.UserPassword(splitMethod(string(decoded[:idx])))
		legacy.Host = string(decoded[idx+1:])
		legacy.Path = ""
		u = &legacy
	}
	query, _ := url.ParseQuery(u.RawQuery)
	host, port, err := linkHostPort(u.Host, 443)
	if err != nil {
		return nil, "", err
	}
	method := u.User.Username()
	password, ok := u.User.Password()
	if !ok {
		decrypted := StrOrBase64Encoded(method)
		decrypted_arr := strings.Split(decrypted, ":")
		if len(decrypted_arr) > 1 {
			method = decrypted_arr[0]
			password = strings.Join(decrypted_arr[1:], ":")
		} else {
			return nil, "", common.NewError("Unsupported shadowsocks")
		}
	}

	tag := u.Fragment
	if i > 0 {
		tag = fmt.Sprintf("%d.%s", i, u.Fragment)
	}
	ss := map[string]interface{}{
		"type":        "shadowsocks",
		"tag":         tag,
		"server":      host,
		"server_port": port,
		"method":      method,
		"password":    password,
	}

	v2ray_type := query.Get("type")
	if len(v2ray_type) > 0 {
		pl_arr := []string{}
		host_header := query.Get("host")
		if query.Get("security") == "tls" {
			pl_arr = append(pl_arr, "tls")
		}
		if v2ray_type == "quic" {
			pl_arr = append(pl_arr, "mode=quic")
		}
		if len(host_header) > 0 {
			pl_arr = append(pl_arr, "host="+host_header)
		}
		ss["plugin"] = "v2ray-plugin"
		// host is appended verbatim, so a ";" inside it begins a further option
		ss["plugin_opts"] = withoutPluginCert(strings.Join(pl_arr, ";"))
	}
	plugin := query.Get("plugin")
	if len(plugin) > 0 {
		pl_arr := strings.Split(plugin, ";")
		if len(pl_arr) > 0 {
			ss["plugin"] = pl_arr[0]
			ss["plugin_opts"] = withoutPluginCert(strings.Join(pl_arr[1:], ";"))
		}
	}
	return &ss, tag, nil
}

// withoutPluginCert strips the cert option from the plugin_opts of a
// shadowsocks node. sing-box's v2ray-plugin takes it as the path of a
// certificate file and reads that file whole, with no size limit, while the
// outbound is created -- on the machine that loads the node, which is the
// panel when the node is imported as an outbound. The author of a link or a
// list has no business picking a file there: "cert=/dev/zero" made the panel
// run out of memory. A certificate can still travel inline, as certRaw.
func withoutPluginCert(pluginOpts string) string {
	options := slices.DeleteFunc(strings.Split(pluginOpts, ";"), func(option string) bool {
		// backslashes in a key are dropped by sing-box: "c\ert" reads as cert too
		key, _, _ := strings.Cut(strings.ReplaceAll(option, `\`, ""), "=")
		return key == "cert"
	})
	return strings.Join(options, ";")
}

// linkAuth returns the password of a link whose whole userinfo is the password,
// colons included, such as "user:pass" for hysteria2 with userpass auth.
func linkAuth(u *url.URL) string {
	auth := u.User.Username()
	if password, ok := u.User.Password(); ok {
		auth += ":" + password
	}
	return auth
}

func splitMethod(userInfo string) (string, string) {
	method, password, _ := strings.Cut(userInfo, ":")
	return method, password
}

func parseNaiveLink(u *url.URL, i int) (*map[string]interface{}, string, error) {
	var address, username, password string

	switch u.Scheme {
	case "http2":
		decoded := StrOrBase64Encoded(u.Hostname())
		// LastIndex, not Index: the userinfo is not escaped inside the base64
		// payload, so a password containing an @ split the string at the wrong
		// place and produced a host of "ss@example.test" out of thin air.
		if idx := strings.LastIndex(decoded, "@"); idx != -1 {
			userInfo := decoded[:idx]
			hostPort := decoded[idx+1:]
			// First colon, so a password containing one stays whole.
			if idx2 := strings.Index(userInfo, ":"); idx2 != -1 {
				username = userInfo[:idx2]
				password = userInfo[idx2+1:]
			} else {
				username = userInfo
			}
			address = hostPort
		} else {
			return nil, "", common.NewError("Invalid naive link (http2)")
		}
	case "naive+https", "naive+quic":
		address = u.Host
		if u.User != nil {
			username = u.User.Username()
			password, _ = u.User.Password()
		}
	default:
		return nil, "", common.NewError("Unsupported naive scheme")
	}
	host, port, err := linkHostPort(address, 443)
	if err != nil {
		return nil, "", err
	}

	tag := u.Fragment
	if i > 0 {
		tag = fmt.Sprintf("%d.%s", i, u.Fragment)
	}
	if tag == "" {
		tag = fmt.Sprintf("naive-%d", i)
	}

	naive := map[string]interface{}{
		"type":        "naive",
		"tag":         tag,
		"server":      host,
		"server_port": port,
		"username":    username,
		"password":    password,
		"tls":         map[string]interface{}{"enabled": true},
	}

	query := u.Query()
	if peer := query.Get("peer"); peer != "" {
		if tls, ok := naive["tls"].(map[string]interface{}); ok {
			tls["server_name"] = peer
		}
	}
	if insecure := query.Get("insecure"); insecure == "1" || insecure == "true" {
		if tls, ok := naive["tls"].(map[string]interface{}); ok {
			tls["insecure"] = true
		}
	}
	if alpn := query.Get("alpn"); alpn != "" {
		if tls, ok := naive["tls"].(map[string]interface{}); ok {
			tls["alpn"] = strings.Split(alpn, ",")
		}
	}
	if u.Scheme == "naive+quic" {
		naive["quic"] = true
	}

	return &naive, tag, nil
}

func getTransport(tp_type string, q *url.Values) map[string]interface{} {
	transport := map[string]interface{}{}
	tp_host := q.Get("host")
	tp_path := q.Get("path")
	switch strings.ToLower(tp_type) {
	case "tcp", "":
		if q.Get("headerType") == "http" {
			transport["type"] = "http"
			if len(tp_host) > 0 {
				transport["host"] = strings.Split(tp_host, ",")
			}
			transport["path"] = tp_path
		}
	case "http", "h2":
		transport["type"] = "http"
		if len(tp_host) > 0 {
			transport["host"] = strings.Split(tp_host, ",")
		}
		transport["path"] = tp_path
	case "ws":
		transport["type"] = "ws"
		transport["path"] = tp_path
		if len(tp_host) > 0 {
			transport["headers"] = map[string]interface{}{
				"Host": tp_host,
			}
		}
	case "quic":
		transport["type"] = "quic"
	case "grpc":
		transport["type"] = "grpc"
		transport["service_name"] = q.Get("serviceName")
	case "httpupgrade":
		transport["type"] = "httpupgrade"
		transport["path"] = tp_path
		transport["host"] = tp_host
	}
	return transport
}

// GetOutboundForClash preserves VLESS encryption and XHTTP for Clash YAML exports,
// as well as the certificate pin of a link of any protocol.
// Regular external links for Happ and sing-box JSON exports stay unchanged.
func GetOutboundForClash(uri string, i int) (*map[string]interface{}, string, error) {
	outbound, tag, err := GetOutbound(uri, i)
	if err != nil || outbound == nil {
		return outbound, tag, err
	}
	u, parseErr := url.Parse(uri)
	if parseErr != nil {
		return outbound, tag, err
	}
	q := u.Query()
	// Unlike sing-box, Mihomo can check the certificate hash a link names.
	// clashService turns this key into the proxy's fingerprint.
	if tls, ok := (*outbound)["tls"].(map[string]interface{}); ok && boolOr(tls["enabled"]) && tls["reality"] == nil {
		if pin := certPinHex(linkCertPin(&q)); pin != "" {
			tls["pinSHA256"] = pin
		}
	}
	if u.Scheme != "vless" {
		return outbound, tag, err
	}
	if encryption := q.Get("encryption"); encryption != "" {
		(*outbound)["encryption"] = encryption
	}
	tp := strings.ToLower(q.Get("type"))
	if tp != "xhttp" && tp != "splithttp" {
		return outbound, tag, err
	}
	transport := map[string]interface{}{"type": "xhttp"}
	for _, key := range []string{"host", "path", "mode"} {
		if q.Has(key) {
			transport[key] = q.Get(key)
		}
	}
	if raw := q.Get("extra"); raw != "" && raw != "null" {
		var extra map[string]interface{}
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.UseNumber()
		if decoder.Decode(&extra) == nil && len(extra) > 0 {
			var trailing interface{}
			if decoder.Decode(&trailing) == io.EOF {
				transport["extra"] = extra
			}
		}
	}
	(*outbound)["transport"] = transport
	return outbound, tag, nil
}

func getTls(security string, q *url.Values) map[string]interface{} {
	tls := map[string]interface{}{}
	tls_fp := q.Get("fp")
	tls_sni := q.Get("sni")
	tls_allow_insecure := q.Get("allowInsecure")
	tls_insecure := q.Get("insecure")
	tls_alpn := q.Get("alpn")
	tls_ech := q.Get("ech")
	disable_sni := q.Get("disable_sni")
	switch security {
	case "tls":
		tls["enabled"] = true
	case "reality":
		tls["enabled"] = true
		tls["reality"] = map[string]interface{}{
			"enabled":    true,
			"public_key": q.Get("pbk"),
			"short_id":   q.Get("sid"),
		}
		// Reality needs uTLS: without it sing-box refuses the whole config.
		// Xray takes a link without fp as chrome.
		if tls_fp == "" {
			tls_fp = "chrome"
		}
	}
	if len(tls_sni) > 0 {
		tls["server_name"] = tls_sni
	}
	if len(tls_alpn) > 0 {
		tls["alpn"] = strings.Split(tls_alpn, ",")
	}
	// A link that gives both insecure and a pin asks for "no CA, but this
	// certificate and no other". The pin hashes the whole certificate while
	// sing-box can pin a public key only, so the pin cannot be passed on:
	// such a link keeps the CA check instead of trusting every certificate.
	pinned := linkCertPin(q) != ""
	if !pinned && (tls_insecure == "1" || tls_insecure == "true" || tls_allow_insecure == "1" || tls_allow_insecure == "true") {
		tls["insecure"] = true
	}
	if len(tls_fp) > 0 {
		tls["utls"] = map[string]interface{}{
			"enabled":     true,
			"fingerprint": tls_fp,
		}
	}
	if ech := echFromLink(tls_ech); ech != nil {
		tls["ech"] = ech
	}
	if disable_sni == "1" || disable_sni == "true" {
		tls["disable_sni"] = true
	}
	return tls
}

// linkCertPin returns the certificate pin a link carries, whichever name it
// has there: getTlsParams writes pinSHA256 (Hysteria) or pcs (Xray).
func linkCertPin(q *url.Values) string {
	if pin := q.Get("pinSHA256"); pin != "" {
		return pin
	}
	return q.Get("pcs")
}

// certPinHex returns pin in the form CertSha256Hex produces, or "" when it is
// not the SHA256 of a single certificate. Hysteria accepts it in upper case
// and with separators too, the way openssl prints a fingerprint.
func certPinHex(pin string) string {
	pin = strings.ToLower(strings.NewReplacer(":", "", "-", "").Replace(strings.TrimSpace(pin)))
	if sum, err := hex.DecodeString(pin); err != nil || len(sum) != sha256.Size {
		return ""
	}
	return pin
}

// echFromLink reads a link's ech value: the base64 ECHConfigList, which
// sing-box takes as a PEM block, or Xray's "domain+DNS" form, whose domain is
// where the config is looked up instead.
func echFromLink(value string) map[string]interface{} {
	// A raw + in the query decodes to a space
	value = strings.ReplaceAll(strings.TrimSpace(value), " ", "+")
	if value == "" {
		return nil
	}
	if list, err := base64.StdEncoding.DecodeString(value); err == nil &&
		len(list) > 2 && int(list[0])<<8|int(list[1]) == len(list)-2 {
		return map[string]interface{}{
			"enabled": true,
			"config":  []string{"-----BEGIN ECH CONFIGS-----", value, "-----END ECH CONFIGS-----"},
		}
	}
	if name, _, found := strings.Cut(value, "+"); found && strings.Contains(name, ".") {
		return map[string]interface{}{
			"enabled":           true,
			"query_server_name": name,
		}
	}
	return nil
}
