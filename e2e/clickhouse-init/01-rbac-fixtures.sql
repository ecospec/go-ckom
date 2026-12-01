CREATE ROLE IF NOT EXISTS ck_orm_e2e_role_analyst;
CREATE ROLE IF NOT EXISTS ck_orm_e2e_role_auditor;
CREATE USER IF NOT EXISTS ck_orm_e2e_transport IDENTIFIED BY 'ck_orm_e2e_transport_password';
GRANT ck_orm_e2e_role_analyst, ck_orm_e2e_role_auditor TO ck_orm_e2e_transport;
GRANT SELECT ON ck_orm_e2e.* TO ck_orm_e2e_role_analyst;
GRANT SELECT ON system.* TO ck_orm_e2e_role_auditor;

CREATE USER IF NOT EXISTS ck_orm_e2e_mtls IDENTIFIED WITH ssl_certificate CN 'ck_orm_e2e_mtls';
GRANT ALL ON ck_orm_e2e.* TO ck_orm_e2e_mtls;
GRANT SELECT ON system.* TO ck_orm_e2e_mtls;
