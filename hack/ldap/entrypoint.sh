#!/bin/sh
# Seeds the lab directory, then runs slapd in the foreground. Passwords come from the environment:
#   LDAP_ADMIN_PASSWORD (cn=admin), LDAP_BIND_PASSWORD (cn=dex,ou=services: Dex's read account),
#   LDAP_PASSWORD_<UID> for each user of users.txt (e.g. LDAP_PASSWORD_ALICE).
set -eu
B=/ldap
C=/etc/ldap-lab
rm -rf "$B/data" "$B/run" && mkdir -p "$B/data" "$B/run"
hash() { slappasswd -h '{SSHA}' -s "$1"; }

sed "s|@ROOTPW@|$(hash "$LDAP_ADMIN_PASSWORD")|" "$C/slapd.conf" > "$B/slapd.conf"

L="$B/seed.ldif"
cat > "$L" <<LDIF
dn: dc=capi,dc=lab
objectClass: dcObject
objectClass: organization
o: CAPI lab
dc: capi

dn: ou=people,dc=capi,dc=lab
objectClass: organizationalUnit
ou: people

dn: ou=groups,dc=capi,dc=lab
objectClass: organizationalUnit
ou: groups

dn: ou=services,dc=capi,dc=lab
objectClass: organizationalUnit
ou: services

dn: cn=dex,ou=services,dc=capi,dc=lab
objectClass: organizationalRole
objectClass: simpleSecurityObject
cn: dex
description: Read account of Dex
userPassword: $(hash "$LDAP_BIND_PASSWORD")

LDIF

groups=""
grep -v '^#' "$C/users.txt" | while read -r uid first last grp; do
  [ -n "$uid" ] || continue
  var="LDAP_PASSWORD_$(echo "$uid" | tr 'a-z' 'A-Z')"
  pw=$(eval "printf '%s' \"\${$var:-}\"")
  [ -n "$pw" ] || { echo "missing $var" >&2; exit 1; }
  cat >> "$L" <<LDIF
dn: uid=$uid,ou=people,dc=capi,dc=lab
objectClass: inetOrgPerson
uid: $uid
cn: $first $last
givenName: $first
sn: $last
displayName: $first $last
mail: $uid@capi.lab
userPassword: $(hash "$pw")

LDIF
done

# Groups (groupOfNames, "member" = DN of the user, like Active Directory).
for g in $(grep -v '^#' "$C/users.txt" | awk '{print $4}' | tr ',' '\n' | grep -v '^-$' | sort -u); do
  printf 'dn: cn=%s,ou=groups,dc=capi,dc=lab\nobjectClass: groupOfNames\ncn: %s\n' "$g" "$g" >> "$L"
  grep -v '^#' "$C/users.txt" | awk -v g="$g" '{n=split($4,a,","); for(i=1;i<=n;i++) if(a[i]==g) print $1}' |
    while read -r uid; do echo "member: uid=$uid,ou=people,dc=capi,dc=lab" >> "$L"; done
  echo >> "$L"
done

slapadd -q -f "$B/slapd.conf" -l "$L"
rm -f "$L"
echo "lab directory dc=capi,dc=lab ready: $(grep -cv '^#' "$C/users.txt") users"
# slapd walks every possible file descriptor at start: with the container default (~1M) that takes seconds.
ulimit -n 1024
# -d 256: log connections, binds and searches (who signs in, and whether the password was right).
exec slapd -f "$B/slapd.conf" -h "ldap://0.0.0.0:3389/" -d 256
