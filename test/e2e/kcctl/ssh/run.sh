#!/bin/sh
# Run from the repository root with an Ubuntu image containing openssh-server and sudo.
set -eu
: "${KC_SSH_TEST_IMAGE:?select a disposable test image}"
d=$(mktemp -d)
trap 'rm -rf "$d"' EXIT
CGO_ENABLED=0 go build -o "$d/probe" ./test/e2e/kcctl/ssh/probe.go
CGO_ENABLED=0 go build -o "$d/kcctl" ./cmd/kcctl
docker run --network none --rm -v "$d:/probe:ro" --entrypoint /bin/sh "$KC_SSH_TEST_IMAGE" -sec '
set -e
mkdir -p /run/sshd
ssh-keygen -q -N "" -t ed25519 -f /key
ssh-keygen -q -N "" -t ed25519 -f /host
printf "test passwd && with spaces\n" >/secret
echo bad >/bad
for u in free pw no cached bad; do
 useradd -m -s /bin/sh "$u"
 echo "$u:$(cat /secret)" | chpasswd
 chmod 0555 "/home/$u"
done
printf "Defaults passwd_tries=1\nfree,cached ALL=(root) NOPASSWD: ALL\npw,bad ALL=(root) ALL\n" >/etc/sudoers.d/kcfixture
chmod 440 /etc/sudoers.d/kcfixture
printf "ListenAddress 127.0.0.1\nListenAddress 127.0.0.2\nPort 2287\nHostKey /host\nPermitRootLogin no\nAuthorizedKeysFile /key.pub\nPasswordAuthentication yes\nAllowUsers free pw no cached bad\n" >/ssh-config
chmod 644 /key.pub
/usr/sbin/sshd -f /ssh-config
echo "[127.0.0.1]:2287 $(cat /host.pub)" >/known
export KC_SSH_KNOWN_HOSTS=/known
timeout 60 /probe/probe
umask 077
mkdir -p "$HOME/.kc"
printf "serverIPs: [127.0.0.1]\n" > /deploy.yaml
printf "hosts: {127.0.0.1: {user: pw, port: 2287, privateKey: /key}}\n" > "$HOME/.kc/ssh.yaml"
precheck() {
    timeout 15 /probe/kcctl clean --force --deploy-config /deploy.yaml "$@"
}
expect_failure() {
    expected=$1
    shift
    if precheck "$@" >/log 2>&1; then echo "unexpected success"; exit 1; fi
    grep -F -- "$expected" /log || { cat /log; exit 1; }
}
expect_failure "--sudo-password-file"
precheck --sudo-password-file /secret
expect_failure "check sudo" --user no --sudo-password-file /secret
# First save an encrypted key passphrase and a separate sudo password.
ssh-keygen -q -N "key-old" -t ed25519 -f /encrypted
cat /encrypted.pub >>/key.pub
precheck --pk-file /encrypted --pk-passwd key-old --sudo-password-file /secret
grep -q "hostKey: SHA256:" "$HOME/.kc/ssh.yaml"
mv /secret /secret.bak
precheck
test ! -e "$HOME/.kc/ssh.key"
grep -q "privateKeyPassword: $(printf %s key-old | base64)" "$HOME/.kc/ssh.yaml"
grep -q "sudoPassword:" "$HOME/.kc/ssh.yaml"
test "$(stat -c %a "$HOME/.kc/ssh.yaml")" = 600
if grep -E "key-old|test passwd|/secret" "$HOME/.kc/ssh.yaml"; then exit 1; fi
recover() {
    : >/prompt
    (for i in $(seq 1 170); do
        if grep -qF "$2 for " /prompt; then
            sleep 0.1
            printf "%s\n" "$1"
            exit 0
        fi
        sleep 0.1
    done) | timeout 25 script -E never -qec "/probe/kcctl clean --force --deploy-config /deploy.yaml" /dev/null >/prompt 2>&1 || { cat /prompt; exit 1; }
    grep -F "$2 for " /prompt
    if grep -F -- "$1" /prompt; then exit 1; fi
    precheck
}
ssh-keygen -p -P "key-old" -N "key-new" -f /encrypted
expect_failure "--pk-passwd"
recover "key-new" "Private key passphrase"
echo "pw:sudo-new" | chpasswd
expect_failure "--sudo-password-file"
recover "sudo-new" "Sudo password"
precheck --user free --passwd "$(cat /secret.bak)"
precheck
echo "free:login-new" | chpasswd
cp "$HOME/.kc/ssh.yaml" /before
expect_failure "--passwd"
cmp /before "$HOME/.kc/ssh.yaml"
recover "login-new" "SSH password"
if grep -E "key-new|sudo-new|login-new" "$HOME/.kc/ssh.yaml"; then exit 1; fi
test ! -e "$HOME/.kc/ssh.key"
grep -q "password: $(printf %s login-new | base64)" "$HOME/.kc/ssh.yaml"
echo "PASS SSH, passphrase and sudo credential rotation"
mv /secret.bak /secret
echo "pw:$(cat /secret)" | chpasswd
echo "[127.0.0.2]:2287 $(cat /host.pub)" >>/known
printf "agents: {127.0.0.2: {}, 127.0.0.3: {}}\n" >>/deploy.yaml
cat > "$HOME/.kc/ssh.yaml" <<EOF
defaults: {port: 2287}
hosts:
  127.0.0.1: {user: pw, passwordFile: /secret}
  127.0.0.2: {user: free, privateKey: /key}
  127.0.0.3: {connection: local}
EOF
precheck
: >/known
expect_failure "key is unknown" --sudo-password-file /secret
echo "[127.0.0.1]:2287 $(head -n 1 /key.pub)" >/known
expect_failure "key mismatch" --sudo-password-file /secret
'
