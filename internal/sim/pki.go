package sim

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

var gvrCSRs = certificatesv1.SchemeGroupVersion.WithResource("certificatesigningrequests")

// The simulated cluster has a real CA: it signs CertificateSigningRequests,
// the admin certificate and service account tokens. Keys are generated per
// cluster and kept with the simulation state.
const (
	caCertKey = "pki/ca.crt"
	caKeyKey  = "pki/ca.key"
	issuer    = "https://kubernetes.default.svc.cluster.local"
)

func (c *Cluster) ca() (*x509.Certificate, *ecdsa.PrivateKey) {
	if cert := c.st.Extra[caCertKey]; cert != "" {
		cb, _ := pem.Decode([]byte(cert))
		kb, _ := pem.Decode([]byte(c.st.Extra[caKeyKey]))
		if cb != nil && kb != nil {
			crt, err1 := x509.ParseCertificate(cb.Bytes)
			key, err2 := x509.ParseECPrivateKey(kb.Bytes)
			if err1 == nil && err2 == nil {
				return crt, key
			}
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	now := c.Clock.Now()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "kubernetes"}, DNSNames: []string{"kubernetes"},
		NotBefore: now.Add(-24 * time.Hour), NotAfter: now.AddDate(10, 0, 0), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		panic(err)
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	if c.st.Extra == nil {
		c.st.Extra = map[string]string{}
	}
	c.st.Extra[caCertKey] = pemString("CERTIFICATE", der)
	c.st.Extra[caKeyKey] = pemString("EC PRIVATE KEY", kb)
	crt, _ := x509.ParseCertificate(der)
	return crt, key
}

func pemString(typ string, der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}))
}

func (c *Cluster) sign(subject pkix.Name, pub crypto.PublicKey, valid time.Duration, usages []x509.ExtKeyUsage, dns []string) (string, error) {
	ca, key := c.ca()
	now := c.Clock.Now()
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return "", err
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: serial, Subject: subject, DNSNames: dns,
		NotBefore: now.Add(-5 * time.Minute), NotAfter: now.Add(valid), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: usages, BasicConstraintsValid: true}, ca, pub, key)
	if err != nil {
		return "", err
	}
	return pemString("CERTIFICATE", der), nil
}

// AdminCredentials returns CA, client certificate and key (PEM) for the admin
// kubeconfig of this cluster.
func (c *Cluster) AdminCredentials() (ca, cert, key string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ca()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", "", err
	}
	if cert, err = c.sign(pkix.Name{CommonName: "kubernetes-admin", Organization: []string{"kubeadm:cluster-admins"}}, k.Public(), 365*24*time.Hour, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, nil); err != nil {
		return "", "", "", err
	}
	kb, err := x509.MarshalECPrivateKey(k)
	return c.st.Extra[caCertKey], cert, pemString("EC PRIVATE KEY", kb), err
}

// CertificateUser authenticates a client certificate (PEM).
func (c *Cluster) CertificateUser(certPEM []byte) (User, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, _ := pem.Decode(certPEM)
	if b == nil {
		return User{}, errors.New("no certificate")
	}
	crt, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return User{}, err
	}
	ca, _ := c.ca()
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	if _, err := crt.Verify(x509.VerifyOptions{Roots: pool, CurrentTime: c.Clock.Now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return User{}, err
	}
	return User{Name: crt.Subject.CommonName, Groups: append(slices.Clone(crt.Subject.Organization), "system:authenticated")}, nil
}

// ---------------------------------------------------------------------------
// Service account tokens

type tokenClaims struct {
	Aud []string `json:"aud"`
	Exp int64    `json:"exp"`
	Iat int64    `json:"iat"`
	Iss string   `json:"iss"`
	Jti string   `json:"jti"`
	K8s struct {
		Namespace      string     `json:"namespace"`
		Pod            *objectRef `json:"pod,omitempty"`
		ServiceAccount objectRef  `json:"serviceaccount"`
	} `json:"kubernetes.io"`
	Nbf int64  `json:"nbf"`
	Sub string `json:"sub"`
}

type objectRef struct {
	Name string `json:"name"`
	UID  string `json:"uid"`
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (c *Cluster) token(sa *corev1.ServiceAccount, pod *corev1.Pod, aud []string, valid time.Duration) (string, metav1.Time) {
	_, key := c.ca()
	now := c.Clock.Now()
	if len(aud) == 0 {
		aud = []string{issuer}
	}
	cl := tokenClaims{Aud: aud, Exp: now.Add(valid).Unix(), Iat: now.Unix(), Nbf: now.Unix(), Iss: issuer, Jti: string(c.newUID()), Sub: "system:serviceaccount:" + sa.Namespace + ":" + sa.Name}
	cl.K8s.Namespace = sa.Namespace
	cl.K8s.ServiceAccount = objectRef{Name: sa.Name, UID: string(sa.UID)}
	if pod != nil {
		cl.K8s.Pod = &objectRef{Name: pod.Name, UID: string(pod.UID)}
	}
	kid := sha256.Sum256([]byte(c.st.Extra[caCertKey]))
	head, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": b64(kid[:])})
	body, _ := json.Marshal(cl)
	msg := b64(head) + "." + b64(body)
	sum := sha256.Sum256([]byte(msg))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		panic(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return msg + "." + b64(sig), metav1.NewTime(now.Add(valid))
}

// IssueToken implements the TokenRequest API.
func (c *Cluster) IssueToken(ns, name string, aud []string, seconds int64) (string, metav1.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	o, err := c.Store.Get(gvrSAs, ns, name)
	if err != nil {
		return "", metav1.Time{}, err
	}
	t, exp := c.token(o.(*corev1.ServiceAccount), nil, aud, time.Duration(seconds)*time.Second)
	return t, exp, nil
}

// TokenUser authenticates a service account token.
func (c *Cluster) TokenUser(token string) (User, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return User{}, errors.New("not a token")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		return User{}, errors.New("invalid signature")
	}
	_, key := c.ca()
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(&key.PublicKey, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return User{}, errors.New("invalid signature")
	}
	var cl tokenClaims
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(body, &cl) != nil {
		return User{}, errors.New("invalid claims")
	}
	if c.Clock.Now().Unix() > cl.Exp {
		return User{}, errors.New("token has expired")
	}
	o, err := c.Store.Get(gvrSAs, cl.K8s.Namespace, cl.K8s.ServiceAccount.Name)
	if err != nil || string(o.(*corev1.ServiceAccount).UID) != cl.K8s.ServiceAccount.UID {
		return User{}, errors.New("service account has been deleted")
	}
	u := ServiceAccountUser(cl.K8s.Namespace, cl.K8s.ServiceAccount.Name)
	u.UID = cl.K8s.ServiceAccount.UID
	return u, nil
}

// syncTokenSecrets fills Secrets of type kubernetes.io/service-account-token.
func (c *Cluster) syncTokenSecrets() {
	for _, s := range listTyped[*corev1.Secret](c, gvrSecrets, "") {
		if s.Type != corev1.SecretTypeServiceAccountToken || len(s.Data[corev1.ServiceAccountTokenKey]) > 0 {
			continue
		}
		o, err := c.Store.Get(gvrSAs, s.Namespace, s.Annotations[corev1.ServiceAccountNameKey])
		if err != nil {
			_ = c.delete(res("secrets"), s, metav1.DeletePropagationBackground)
			continue
		}
		sa := o.(*corev1.ServiceAccount)
		tok, _ := c.token(sa, nil, nil, 10*365*24*time.Hour)
		if s.Data == nil {
			s.Data = map[string][]byte{}
		}
		s.Data[corev1.ServiceAccountTokenKey] = []byte(tok)
		s.Data[corev1.ServiceAccountRootCAKey] = []byte(c.st.Extra[caCertKey])
		s.Data[corev1.ServiceAccountNamespaceKey] = []byte(s.Namespace)
		s.Annotations[corev1.ServiceAccountUIDKey] = string(sa.UID)
		_, _ = c.Store.Update(gvrSecrets, s)
	}
}

// ---------------------------------------------------------------------------
// CertificateSigningRequests

func parseCSR(b []byte) (*x509.CertificateRequest, error) {
	block, _ := pem.Decode(b)
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		return nil, errors.New("PEM block type must be CERTIFICATE REQUEST")
	}
	return x509.ParseCertificateRequest(block.Bytes)
}

func csrCondition(csr *certificatesv1.CertificateSigningRequest, t certificatesv1.RequestConditionType) bool {
	return slices.ContainsFunc(csr.Status.Conditions, func(c certificatesv1.CertificateSigningRequestCondition) bool { return c.Type == t })
}

// syncCSRs signs approved requests of the built-in signers.
func (c *Cluster) syncCSRs() {
	for _, csr := range listTyped[*certificatesv1.CertificateSigningRequest](c, gvrCSRs, "") {
		if !csrCondition(csr, certificatesv1.CertificateApproved) || csrCondition(csr, certificatesv1.CertificateFailed) || len(csr.Status.Certificate) > 0 ||
			!strings.HasPrefix(csr.Spec.SignerName, "kubernetes.io/") || csr.Spec.SignerName == "kubernetes.io/legacy-unknown" {
			continue
		}
		req, err := parseCSR(csr.Spec.Request)
		if err != nil {
			continue
		}
		usage := x509.ExtKeyUsageClientAuth
		if csr.Spec.SignerName == certificatesv1.KubeletServingSignerName {
			usage = x509.ExtKeyUsageServerAuth
		}
		valid := time.Duration(ptr.Deref(csr.Spec.ExpirationSeconds, 365*24*3600)) * time.Second
		cert, err := c.sign(req.Subject, req.PublicKey, valid, []x509.ExtKeyUsage{usage}, req.DNSNames)
		if err != nil {
			now := c.now()
			csr.Status.Conditions = append(csr.Status.Conditions, certificatesv1.CertificateSigningRequestCondition{Type: certificatesv1.CertificateFailed, Status: corev1.ConditionTrue,
				Reason: "SignerValidationFailure", Message: fmt.Sprint(err), LastUpdateTime: now, LastTransitionTime: now})
		} else {
			csr.Status.Certificate = []byte(cert)
		}
		_, _ = c.Store.Update(gvrCSRs, csr)
	}
}
