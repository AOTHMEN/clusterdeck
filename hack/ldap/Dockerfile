# OpenLDAP directory of the local lab, standing for a company's Active Directory / LDAP. Built locally (any CPU
# architecture) and loaded into the hub cluster by hack/hub-up.sh. Not for production: the data is seeded at
# every start from users.txt, with the passwords given in the environment.
FROM alpine:3.22
RUN apk add --no-cache openldap openldap-back-mdb openldap-clients \
 && addgroup -S -g 10389 ldaplab && adduser -S -D -H -u 10389 -G ldaplab ldaplab \
 && mkdir -p /ldap && chown ldaplab:ldaplab /ldap
COPY slapd.conf users.txt entrypoint.sh /etc/ldap-lab/
USER 10389:10389
EXPOSE 3389
ENTRYPOINT ["/bin/sh", "/etc/ldap-lab/entrypoint.sh"]
