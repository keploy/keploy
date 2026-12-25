package dynamicval

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

type realPublicSchema struct {
	name   string
	source string
	tables []string
}

// realPublicSchemas collects table names from 23 well-known public SQL schemas
// (from their official SQL/migration definitions) to test MatchTableNameVerdict
// against genuine production naming conventions rather than synthetic strings.
var realPublicSchemas = []realPublicSchema{
	{
		name:   "WordPress",
		source: "wp-admin/includes/schema.php (core + multisite)",
		tables: []string{
			"wp_posts", "wp_postmeta", "wp_users", "wp_usermeta",
			"wp_comments", "wp_commentmeta", "wp_options", "wp_terms",
			"wp_term_taxonomy", "wp_term_relationships", "wp_termmeta", "wp_links",
			"wp_blogs", "wp_blogmeta", "wp_site", "wp_sitemeta",
			"wp_signups", "wp_registration_log",
			"wp_2_posts", "wp_2_postmeta", "wp_2_options",
			"wp_3_posts", "wp_3_postmeta", "wp_3_options",
		},
	},
	{
		name:   "WooCommerce",
		source: "includes/class-wc-install.php + action-scheduler",
		tables: []string{
			"wp_woocommerce_sessions", "wp_woocommerce_api_keys",
			"wp_woocommerce_attribute_taxonomies", "wp_woocommerce_downloadable_product_permissions",
			"wp_woocommerce_order_items", "wp_woocommerce_order_itemmeta",
			"wp_woocommerce_tax_rates", "wp_woocommerce_tax_rate_locations",
			"wp_woocommerce_shipping_zones", "wp_woocommerce_shipping_zone_locations",
			"wp_woocommerce_shipping_zone_methods", "wp_woocommerce_payment_tokens",
			"wp_woocommerce_payment_tokenmeta", "wp_woocommerce_log",
			"wp_wc_product_meta_lookup", "wp_wc_tax_rate_classes",
			"wp_wc_reserved_stock", "wp_wc_order_stats",
			"wp_wc_order_product_lookup", "wp_wc_order_tax_lookup",
			"wp_wc_order_coupon_lookup", "wp_wc_admin_notes",
			"wp_wc_admin_note_actions", "wp_wc_customer_lookup",
			"wp_wc_category_lookup", "wp_wc_orders",
			"wp_wc_order_addresses", "wp_wc_order_operational_data",
			"wp_wc_orders_meta", "wp_wc_webhooks",
			"wp_wc_download_log", "wp_wc_rate_limits",
			"wp_actionscheduler_actions", "wp_actionscheduler_claims",
			"wp_actionscheduler_groups", "wp_actionscheduler_logs",
		},
	},
	{
		name:   "Magento 2",
		source: "app/code/Magento/*/etc/db_schema.xml",
		tables: []string{
			"admin_user", "admin_passwords", "authorization_role", "authorization_rule",
			"catalog_category_entity", "catalog_category_entity_datetime",
			"catalog_category_entity_decimal", "catalog_category_entity_int",
			"catalog_category_entity_text", "catalog_category_entity_varchar",
			"catalog_category_product", "catalog_category_product_index",
			"catalog_product_entity", "catalog_product_entity_datetime",
			"catalog_product_entity_decimal", "catalog_product_entity_gallery",
			"catalog_product_entity_int", "catalog_product_entity_media_gallery",
			"catalog_product_entity_media_gallery_value", "catalog_product_entity_text",
			"catalog_product_entity_tier_price", "catalog_product_entity_varchar",
			"catalog_product_index_eav", "catalog_product_index_eav_idx", "catalog_product_index_eav_tmp",
			"catalog_product_index_price", "catalog_product_index_price_idx", "catalog_product_index_price_tmp",
			"catalog_product_link", "catalog_product_option",
			"catalog_product_relation", "catalog_product_super_attribute",
			"catalog_product_website", "cataloginventory_stock",
			"cataloginventory_stock_item", "cataloginventory_stock_status",
			"catalogrule", "catalogrule_product",
			"catalogsearch_fulltext_scope1", "catalogsearch_fulltext_scope2", "cms_block", "cms_page",
			"core_config_data", "cron_schedule",
			"customer_address_entity", "customer_entity", "customer_group",
			"directory_country", "directory_country_region", "directory_currency_rate",
			"eav_attribute", "eav_attribute_group", "eav_attribute_option",
			"eav_attribute_set", "eav_entity_type", "flag",
			"inventory_reservation", "inventory_source", "inventory_source_item",
			"inventory_stock", "inventory_stock_1", "inventory_stock_2",
			"newsletter_subscriber", "oauth_consumer", "oauth_nonce",
			"oauth_token", "oauth_token_request_log", "patch_list",
			"queue", "queue_message", "queue_message_status",
			"quote", "quote_address", "quote_item", "quote_payment", "quote_shipping_rate",
			"sales_creditmemo", "sales_invoice", "sales_order", "sales_order_address",
			"sales_order_grid", "sales_order_item", "sales_order_payment",
			"sales_order_status", "sales_order_status_history", "sales_order_tax",
			"sales_shipment", "sales_shipment_track", "salesrule", "salesrule_coupon",
			"search_query", "sequence_creditmemo_0", "sequence_creditmemo_1",
			"sequence_invoice_0", "sequence_invoice_1",
			"sequence_order_0", "sequence_order_1", "sequence_order_2",
			"sequence_shipment_0", "sequence_shipment_1", "session", "setup_module",
			"store", "store_group", "store_website",
			"tax_calculation", "tax_calculation_rate", "tax_class",
			"url_rewrite", "wishlist", "wishlist_item",
		},
	},
	{
		name:   "Drupal",
		source: "core/modules/*/src/Entity + core.install",
		tables: []string{
			"node", "node_field_data", "node_revision", "node_field_revision",
			"node_access", "node__body", "node__comment", "node__field_image",
			"node__field_tags", "users", "users_field_data", "users_data",
			"user__roles", "user__user_picture",
			"taxonomy_term_data", "taxonomy_term_field_data", "taxonomy_term__parent", "taxonomy_index",
			"comment", "comment_field_data", "comment__comment_body", "comment_entity_statistics",
			"file_managed", "file_usage",
			"block_content", "block_content_field_data",
			"menu_link_content", "menu_link_content_data", "menu_tree",
			"path_alias", "path_alias_revision",
			"config", "key_value", "key_value_expire",
			"cache_bootstrap", "cache_config", "cache_container", "cache_data",
			"cache_default", "cache_discovery", "cache_dynamic_page_cache",
			"cache_entity", "cache_menu", "cache_page", "cache_render", "cachetags",
			"sessions", "sequences", "queue", "batch", "router", "semaphore",
			"watchdog", "history", "flood",
			"shortcut", "shortcut_field_data",
			"search_dataset", "search_index", "search_total",
		},
	},
	{
		name:   "Odoo",
		source: "odoo/addons/{base,mail,account,product,sale,purchase,stock,crm,hr,project,mrp}",
		tables: []string{
			"ir_model", "ir_model_fields", "ir_model_data", "ir_model_access",
			"ir_model_constraint", "ir_model_relation", "ir_module_module",
			"ir_module_module_dependency", "ir_act_window", "ir_act_server",
			"ir_act_report_xml", "ir_attachment", "ir_config_parameter", "ir_cron",
			"ir_default", "ir_filters", "ir_logging", "ir_mail_server",
			"ir_property", "ir_rule", "ir_sequence", "ir_ui_menu", "ir_ui_view",
			"res_users", "res_partner", "res_company", "res_country",
			"res_country_state", "res_currency", "res_currency_rate",
			"res_groups", "res_groups_users_rel", "res_lang",
			"res_bank", "res_partner_bank", "res_partner_category",
			"mail_message", "mail_followers", "mail_notification",
			"mail_activity", "mail_channel", "mail_alias", "mail_template",
			"account_account", "account_journal", "account_move",
			"account_move_line", "account_payment", "account_tax", "account_analytic_account",
			"product_template", "product_product", "product_category", "product_pricelist",
			"sale_order", "sale_order_line", "purchase_order", "purchase_order_line",
			"stock_picking", "stock_move", "stock_move_line", "stock_quant",
			"stock_location", "stock_warehouse",
			"crm_lead", "hr_employee", "hr_department",
			"project_project", "project_task", "mrp_production", "mrp_bom",
		},
	},
	{
		name:   "Django + auth",
		source: "django/contrib/{auth,contenttypes,sessions,admin,sites,flatpages,redirects}/migrations",
		tables: []string{
			"django_migrations", "django_content_type", "django_session",
			"django_admin_log", "django_site", "django_flatpage",
			"django_flatpage_sites", "django_redirect",
			"auth_permission", "auth_group", "auth_group_permissions",
			"auth_user", "auth_user_groups", "auth_user_user_permissions",
		},
	},
	{
		name:   "Rails + Active Storage",
		source: "activestorage/db/migrate + actiontext + actionmailbox + solid_{queue,cache,cable}",
		tables: []string{
			"schema_migrations", "ar_internal_metadata",
			"active_storage_blobs", "active_storage_attachments", "active_storage_variant_records",
			"action_text_rich_texts", "action_mailbox_inbound_emails",
			"solid_queue_jobs", "solid_queue_scheduled_executions",
			"solid_queue_ready_executions", "solid_queue_claimed_executions",
			"solid_queue_blocked_executions", "solid_queue_failed_executions",
			"solid_queue_recurring_executions", "solid_queue_pauses",
			"solid_queue_processes", "solid_queue_semaphores",
			"solid_cache_entries", "solid_cable_messages",
			"users", "sessions", "articles", "comments",
		},
	},
	{
		name:   "Laravel + Telescope",
		source: "database/migrations + laravel/{sanctum,passport,telescope,pulse}",
		tables: []string{
			"migrations", "users", "password_reset_tokens", "personal_access_tokens",
			"sessions", "cache", "cache_locks", "jobs", "job_batches", "failed_jobs",
			"notifications", "telescope_entries", "telescope_entries_tags",
			"telescope_monitoring", "oauth_auth_codes", "oauth_access_tokens",
			"oauth_refresh_tokens", "oauth_clients", "oauth_personal_access_clients",
			"pulse_values", "pulse_entries", "pulse_aggregates",
		},
	},
	{
		name:   "Keycloak",
		source: "model/jpa/src/main/resources/META-INF/jpa-changelog-*.xml",
		tables: []string{
			"REALM", "REALM_ATTRIBUTE", "REALM_DEFAULT_GROUPS", "REALM_ENABLED_EVENT_TYPES",
			"REALM_EVENTS_LISTENERS", "REALM_LOCALIZATIONS", "REALM_REQUIRED_CREDENTIAL",
			"REALM_SMTP_CONFIG", "REALM_SUPPORTED_LOCALES",
			"CLIENT", "CLIENT_ATTRIBUTES", "CLIENT_AUTH_FLOW_BINDINGS",
			"CLIENT_INITIAL_ACCESS", "CLIENT_NODE_REGISTRATIONS",
			"CLIENT_SCOPE", "CLIENT_SCOPE_ATTRIBUTES", "CLIENT_SCOPE_CLIENT",
			"CLIENT_SCOPE_ROLE_MAPPING", "CLIENT_SESSION", "CLIENT_SESSION_AUTH_STATUS",
			"CLIENT_SESSION_NOTE", "CLIENT_SESSION_PROT_MAPPER", "CLIENT_SESSION_ROLE",
			"CLIENT_USER_SESSION_NOTE", "COMPONENT", "COMPONENT_CONFIG", "CREDENTIAL",
			"DEFAULT_CLIENT_SCOPE", "EVENT_ENTITY", "ADMIN_EVENT_ENTITY",
			"FED_USER_ATTRIBUTE", "FED_USER_CONSENT", "FED_USER_CREDENTIAL",
			"FED_USER_GROUP_MEMBERSHIP", "FED_USER_REQUIRED_ACTION", "FED_USER_ROLE_MAPPING",
			"FEDERATED_IDENTITY", "FEDERATED_USER",
			"GROUP_ATTRIBUTE", "GROUP_ROLE_MAPPING",
			"IDENTITY_PROVIDER", "IDENTITY_PROVIDER_CONFIG",
			"IDENTITY_PROVIDER_MAPPER", "IDP_MAPPER_CONFIG",
			"KEYCLOAK_GROUP", "KEYCLOAK_ROLE", "MIGRATION_MODEL",
			"OFFLINE_CLIENT_SESSION", "OFFLINE_USER_SESSION",
			"ORG", "ORG_DOMAIN", "POLICY_CONFIG",
			"PROTOCOL_MAPPER", "PROTOCOL_MAPPER_CONFIG", "REDIRECT_URIS",
			"REQUIRED_ACTION_PROVIDER", "RESOURCE_ATTRIBUTE", "RESOURCE_POLICY",
			"RESOURCE_SCOPE", "RESOURCE_SERVER", "RESOURCE_SERVER_PERM_TICKET",
			"RESOURCE_SERVER_POLICY", "RESOURCE_SERVER_RESOURCE", "RESOURCE_SERVER_SCOPE",
			"RESOURCE_URIS", "ROLE_ATTRIBUTE", "SCOPE_MAPPING", "SCOPE_POLICY",
			"USER_ATTRIBUTE", "USER_CONSENT", "USER_CONSENT_CLIENT_SCOPE", "USER_ENTITY",
			"USER_FEDERATION_CONFIG", "USER_FEDERATION_MAPPER",
			"USER_FEDERATION_MAPPER_CONFIG", "USER_FEDERATION_PROVIDER",
			"USER_GROUP_MEMBERSHIP", "USER_REQUIRED_ACTION", "USER_ROLE_MAPPING",
			"USER_SESSION", "USER_SESSION_NOTE", "USERNAME_LOGIN_FAILURE", "WEB_ORIGINS",
			"AUTHENTICATION_EXECUTION", "AUTHENTICATION_FLOW",
			"AUTHENTICATOR_CONFIG", "AUTHENTICATOR_CONFIG_ENTRY",
			"ASSOCIATED_POLICY", "BROKER_LINK", "COMPOSITE_ROLE",
			"DATABASECHANGELOG", "DATABASECHANGELOGLOCK",
		},
	},
	{
		name:   "Quartz (QRTZ_*)",
		source: "quartz/src/main/resources/org/quartz/impl/jdbcjobstore/tables_postgres.sql",
		tables: []string{
			"QRTZ_JOB_DETAILS", "QRTZ_TRIGGERS", "QRTZ_SIMPLE_TRIGGERS",
			"QRTZ_CRON_TRIGGERS", "QRTZ_SIMPROP_TRIGGERS", "QRTZ_BLOB_TRIGGERS",
			"QRTZ_CALENDARS", "QRTZ_PAUSED_TRIGGER_GRPS", "QRTZ_FIRED_TRIGGERS",
			"QRTZ_SCHEDULER_STATE", "QRTZ_LOCKS",
		},
	},
	{
		name:   "Flowable/Activiti (ACT_*)",
		source: "modules/flowable-engine/src/main/resources/org/flowable/db/create/flowable.postgres.create.*.sql",
		tables: []string{
			"ACT_GE_PROPERTY", "ACT_GE_BYTEARRAY",
			"ACT_RE_DEPLOYMENT", "ACT_RE_MODEL", "ACT_RE_PROCDEF",
			"ACT_RU_EXECUTION", "ACT_RU_JOB", "ACT_RU_TIMER_JOB",
			"ACT_RU_SUSPENDED_JOB", "ACT_RU_DEADLETTER_JOB", "ACT_RU_HISTORY_JOB",
			"ACT_RU_TASK", "ACT_RU_IDENTITYLINK", "ACT_RU_VARIABLE",
			"ACT_RU_EVENT_SUBSCR", "ACT_RU_ACTINST", "ACT_RU_ENTITYLINK",
			"ACT_RU_EXTERNAL_JOB", "ACT_EVT_LOG", "ACT_PROCDEF_INFO",
			"ACT_HI_PROCINST", "ACT_HI_ACTINST", "ACT_HI_TASKINST",
			"ACT_HI_VARINST", "ACT_HI_DETAIL", "ACT_HI_COMMENT",
			"ACT_HI_ATTACHMENT", "ACT_HI_IDENTITYLINK", "ACT_HI_ENTITYLINK",
			"ACT_HI_TSK_LOG",
			"ACT_ID_PROPERTY", "ACT_ID_BYTEARRAY", "ACT_ID_GROUP",
			"ACT_ID_MEMBERSHIP", "ACT_ID_USER", "ACT_ID_INFO",
			"ACT_ID_TOKEN", "ACT_ID_PRIV", "ACT_ID_PRIV_MAPPING",
		},
	},
	{
		name:   "Spring Batch",
		source: "spring-batch-core/src/main/resources/org/springframework/batch/core/schema-mysql.sql",
		tables: []string{
			"BATCH_JOB_INSTANCE", "BATCH_JOB_EXECUTION",
			"BATCH_JOB_EXECUTION_PARAMS", "BATCH_STEP_EXECUTION",
			"BATCH_STEP_EXECUTION_CONTEXT", "BATCH_JOB_EXECUTION_CONTEXT",
			"BATCH_STEP_EXECUTION_SEQ", "BATCH_JOB_EXECUTION_SEQ", "BATCH_JOB_SEQ",
		},
	},
	{
		name:   "Spring Session",
		source: "spring-session-jdbc/src/main/resources/org/springframework/session/jdbc/schema-postgresql.sql",
		tables: []string{
			"SPRING_SESSION", "SPRING_SESSION_ATTRIBUTES",
		},
	},
	{
		name:   "Flyway",
		source: "flyway-core schema history table (current + legacy)",
		tables: []string{
			"flyway_schema_history", "schema_version",
		},
	},
	{
		name:   "Liquibase",
		source: "liquibase-core StandardChangeLogHistoryService + StandardLockService",
		tables: []string{
			"DATABASECHANGELOG", "DATABASECHANGELOGLOCK",
		},
	},
	{
		name:   "Sakila",
		source: "MySQL official sakila-schema.sql",
		tables: []string{
			"actor", "address", "category", "city", "country", "customer",
			"film", "film_actor", "film_category", "film_text", "inventory",
			"language", "payment", "rental", "staff", "store",
			"actor_info", "customer_list", "film_list",
			"nicer_but_slower_film_list", "sales_by_film_category",
			"sales_by_store", "staff_list",
		},
	},
	{
		name:   "Northwind",
		source: "Microsoft official instnwnd.sql",
		tables: []string{
			"Categories", "CustomerCustomerDemo", "CustomerDemographics",
			"Customers", "Employees", "EmployeeTerritories", "Order Details",
			"Orders", "Products", "Region", "Shippers", "Suppliers",
			"Territories",
		},
	},
	{
		name:   "AdventureWorks",
		source: "Microsoft official instawdb.sql",
		tables: []string{
			"Person.Address", "Person.AddressType", "Person.BusinessEntity",
			"Person.BusinessEntityAddress", "Person.BusinessEntityContact",
			"Person.ContactType", "Person.CountryRegion", "Person.EmailAddress",
			"Person.Password", "Person.Person", "Person.PersonPhone",
			"Person.PhoneNumberType", "Person.StateProvince",
			"HumanResources.Department", "HumanResources.Employee",
			"HumanResources.EmployeeDepartmentHistory", "HumanResources.EmployeePayHistory",
			"HumanResources.JobCandidate", "HumanResources.Shift",
			"Production.BillOfMaterials", "Production.Culture", "Production.Document",
			"Production.Illustration", "Production.Location", "Production.Product",
			"Production.ProductCategory", "Production.ProductCostHistory",
			"Production.ProductDescription", "Production.ProductDocument",
			"Production.ProductInventory", "Production.ProductListPriceHistory",
			"Production.ProductModel", "Production.ProductModelIllustration",
			"Production.ProductModelProductDescriptionCulture", "Production.ProductPhoto",
			"Production.ProductProductPhoto", "Production.ProductReview",
			"Production.ProductSubcategory", "Production.ScrapReason",
			"Production.TransactionHistory", "Production.TransactionHistoryArchive",
			"Production.UnitMeasure", "Production.WorkOrder", "Production.WorkOrderRouting",
			"Purchasing.ProductVendor", "Purchasing.PurchaseOrderDetail",
			"Purchasing.PurchaseOrderHeader", "Purchasing.ShipMethod", "Purchasing.Vendor",
			"Sales.CountryRegionCurrency", "Sales.CreditCard", "Sales.Currency",
			"Sales.CurrencyRate", "Sales.Customer", "Sales.PersonCreditCard",
			"Sales.SalesOrderDetail", "Sales.SalesOrderHeader",
			"Sales.SalesOrderHeaderSalesReason", "Sales.SalesPerson",
			"Sales.SalesPersonQuotaHistory", "Sales.SalesReason", "Sales.SalesTaxRate",
			"Sales.SalesTerritory", "Sales.SalesTerritoryHistory",
			"Sales.ShoppingCartItem", "Sales.SpecialOffer",
			"Sales.SpecialOfferProduct", "Sales.Store",
			"dbo.AWBuildVersion", "dbo.DatabaseLog", "dbo.ErrorLog",
		},
	},
	{
		name:   "Moodle",
		source: "lib/db/install.xml + core mod/enrol/logstore plugins",
		tables: []string{
			"mdl_user", "mdl_user_enrolments", "mdl_user_info_category",
			"mdl_user_info_data", "mdl_user_info_field", "mdl_user_lastaccess",
			"mdl_user_preferences", "mdl_user_private_key",
			"mdl_course", "mdl_course_categories", "mdl_course_completions",
			"mdl_course_completion_criteria", "mdl_course_modules",
			"mdl_course_modules_completion", "mdl_course_sections",
			"mdl_context", "mdl_role", "mdl_role_assignments",
			"mdl_role_capabilities", "mdl_role_context_levels", "mdl_role_names",
			"mdl_enrol", "mdl_groups", "mdl_groups_members",
			"mdl_groupings", "mdl_groupings_groups",
			"mdl_grade_categories", "mdl_grade_grades", "mdl_grade_items", "mdl_grade_outcomes",
			"mdl_assign", "mdl_assign_grades", "mdl_assign_submission",
			"mdl_quiz", "mdl_quiz_attempts", "mdl_quiz_grades", "mdl_quiz_slots",
			"mdl_question", "mdl_question_answers", "mdl_question_attempts", "mdl_question_categories",
			"mdl_forum", "mdl_forum_discussions", "mdl_forum_posts", "mdl_forum_subscriptions",
			"mdl_files", "mdl_files_reference",
			"mdl_config", "mdl_config_log", "mdl_config_plugins",
			"mdl_sessions", "mdl_logstore_standard_log",
			"mdl_task_adhoc", "mdl_task_scheduled",
			"mdl_message", "mdl_notifications", "mdl_badge", "mdl_badge_issued",
			"mdl_cohort", "mdl_cohort_members", "mdl_tag", "mdl_tag_instance",
			"mdl_modules", "mdl_scale", "mdl_event",
			"mdl_oauth2_issuer", "mdl_oauth2_endpoint", "mdl_oauth2_user_field_mapping",
			"mdl_oauth2_system_account", "mdl_oauth2_access_token", "mdl_oauth2_refresh_token",
			"mdl_h5p", "mdl_h5p_libraries", "mdl_h5p_contents_libraries",
			"mdl_lti", "mdl_lti_types", "mdl_scorm", "mdl_scorm_scoes",
		},
	},
	{
		name:   "GitLab",
		source: "db/structure.sql (core, CI, partitioned p_ci_*, packages, security)",
		tables: []string{
			"users", "namespaces", "projects", "project_settings",
			"project_features", "project_authorizations", "project_mirror_data",
			"project_repository_states", "members", "routes", "redirect_routes",
			"issues", "issue_assignees", "issue_links", "issue_metrics",
			"merge_requests", "merge_request_diffs", "merge_request_diff_commits",
			"merge_request_diff_files", "merge_request_metrics",
			"notes", "note_diff_files", "labels", "label_links", "label_priorities",
			"milestones", "epics", "boards", "lists", "todos", "events",
			"push_event_payloads", "snippets", "releases", "release_links",
			"deployments", "environments", "clusters",
			"ci_pipelines", "ci_stages", "ci_builds", "ci_builds_metadata",
			"ci_build_trace_chunks", "ci_job_artifacts", "ci_runners",
			"ci_runner_projects", "ci_variables", "ci_group_variables",
			"ci_pipeline_schedules", "ci_pipeline_variables", "ci_refs",
			"ci_resource_groups", "ci_sources_pipelines", "ci_triggers",
			"p_ci_builds", "p_ci_builds_100", "p_ci_builds_101", "p_ci_builds_metadata", "p_ci_job_artifacts",
			"p_ci_pipelines", "p_ci_stages", "p_ci_runner_machine_builds", "ci_runner_machines",
			"packages_packages", "packages_package_files", "container_repositories",
			"protected_branches", "protected_tags", "deploy_keys_projects",
			"keys", "gpg_keys", "personal_access_tokens",
			"oauth_applications", "oauth_access_tokens", "oauth_openid_requests",
			"scim_identities", "scim_oauth_access_tokens", "saml_providers", "ldap_group_links",
			"x509_certificates", "x509_issuers", "x509_commit_signatures",
			"dora_daily_metrics", "zoekt_indices", "zoekt_nodes", "zoekt_repositories",
			"web_hooks", "web_hook_logs", "audit_events",
			"vulnerability_occurrences", "vulnerabilities", "geo_nodes",
			"uploads", "lfs_objects", "lfs_objects_projects",
			"schema_migrations", "ar_internal_metadata",
		},
	},
	{
		name:   "Kong",
		source: "kong/db/migrations/core/*.lua + bundled plugins",
		tables: []string{
			"services", "routes", "plugins", "consumers", "certificates",
			"snis", "ca_certificates", "upstreams", "targets", "tags",
			"workspaces", "clustering_data_planes", "parameters", "locks",
			"keys", "key_sets", "vaults", "filter_chains", "sm_vaults",
			"schema_meta", "keyauth_credentials", "basicauth_credentials",
			"hmacauth_credentials", "jwt_secrets", "oauth2_credentials",
			"oauth2_authorization_codes", "oauth2_tokens", "acls",
			"ratelimiting_metrics", "response_ratelimiting_metrics",
			"sessions", "ttls", "acme_storage", "degraphql_routes",
		},
	},
	{
		name:   "Camunda",
		source: "engine/src/main/resources/org/camunda/bpm/engine/db/create/postgres_{engine,identity}_*.sql",
		tables: []string{
			"ACT_GE_PROPERTY", "ACT_GE_BYTEARRAY", "ACT_GE_SCHEMA_LOG",
			"ACT_RE_DEPLOYMENT", "ACT_RE_PROCDEF", "ACT_RE_CASE_DEF",
			"ACT_RE_DECISION_DEF", "ACT_RE_DECISION_REQ_DEF", "ACT_RE_CAMFORMDEF",
			"ACT_RU_EXECUTION", "ACT_RU_JOB", "ACT_RU_JOBDEF", "ACT_RU_TASK",
			"ACT_RU_IDENTITYLINK", "ACT_RU_VARIABLE", "ACT_RU_EVENT_SUBSCR",
			"ACT_RU_INCIDENT", "ACT_RU_AUTHORIZATION", "ACT_RU_FILTER",
			"ACT_RU_METER_LOG", "ACT_RU_TASK_METER_LOG", "ACT_RU_EXT_TASK",
			"ACT_RU_BATCH", "ACT_RU_CASE_EXECUTION", "ACT_RU_CASE_SENTRY_PART",
			"ACT_HI_PROCINST", "ACT_HI_ACTINST", "ACT_HI_TASKINST",
			"ACT_HI_VARINST", "ACT_HI_DETAIL", "ACT_HI_IDENTITYLINK",
			"ACT_HI_COMMENT", "ACT_HI_ATTACHMENT", "ACT_HI_OP_LOG",
			"ACT_HI_INCIDENT", "ACT_HI_JOB_LOG", "ACT_HI_BATCH",
			"ACT_HI_EXT_TASK_LOG", "ACT_HI_DECINST", "ACT_HI_DEC_IN",
			"ACT_HI_DEC_OUT", "ACT_HI_CASEINST", "ACT_HI_CASEACTINST",
			"ACT_ID_GROUP", "ACT_ID_MEMBERSHIP", "ACT_ID_USER",
			"ACT_ID_INFO", "ACT_ID_TENANT", "ACT_ID_TENANT_MEMBER",
		},
	},
	{
		name:   "SAP-style ERP",
		source: "SAP ECC / S/4HANA canonical DDIC tables (MM, SD, FI, CO, PP, BP, BC, IDoc)",
		tables: []string{
			"MARA", "MARC", "MARD", "MAKT", "MARM", "MBEW", "MVKE",
			"KNA1", "KNB1", "KNVV", "KNVP",
			"LFA1", "LFB1", "LFM1",
			"VBAK", "VBAP", "VBEP", "VBFA", "VBKD", "VBPA", "VBUK", "VBUP",
			"LIKP", "LIPS", "VBRK", "VBRP",
			"EKKO", "EKPO", "EKET", "EKBE", "EKKN", "EBAN",
			"BKPF", "BSEG", "BSID", "BSAD", "BSIK", "BSAK", "BSIS", "BSAS",
			"FAGLFLEXA", "FAGLFLEXT", "SKA1", "SKB1", "SKAT",
			"CSKS", "CSKT", "COEP", "COBK", "COSP", "COSS",
			"AUFK", "AFKO", "AFPO", "RESB",
			"MKPF", "MSEG", "MATDOC", "ACDOCA",
			"BUT000", "BUT020", "ADRC", "ADR6",
			"A001", "A002", "A004", "A005", "A016", "A017", "A018", "A073",
			"PA0000", "PA0001", "PA0002", "PA0006", "PA0008", "PA0105",
			"HRP1000", "HRP1001",
			"T000", "T001", "T001B", "T001K", "T001W", "T001L",
			"T005", "T005T", "T005U", "T006", "T006A", "T007A",
			"T023", "T023T", "T024", "T024E", "T134", "T134T", "T161", "T161T",
			"TCURR", "TCURX", "TVAK", "TVAKT", "TVFK", "TVFKT", "TVLK", "TVLKT",
			"TVKO", "TVTW", "TSPA",
			"USR02", "USR21", "USOBT", "USOBX",
			"AGR_DEFINE", "AGR_USERS", "AGR_1250", "AGR_1251", "AGR_1252", "AGR_TCODES",
			"DD02L", "DD02T", "DD03L", "DD03T", "DD04L", "DD04T", "DD07L", "DD07T",
			"NRIV", "CDHDR", "CDPOS", "EDIDC", "EDID4", "EDIDS",
			"SOFM", "SOOD", "SOOS", "STXH", "STXL", "SWWWIHEAD", "SWW_WI2OBJ", "BALHDR", "BALDAT",
		},
	},
}

// TestRealPublicSchemas_PartA_AllIntraSchemaPairsDifferent checks that for
// selected tables from 23 well-known schemas (including SAP-style ERP names),
// EVERY ordered pair of two distinct table names inside the same schema is
// classified VerdictDifferent. Prints per-schema counts and every pair that
// is not VerdictDifferent.
func TestRealPublicSchemas_PartA_AllIntraSchemaPairsDifferent(t *testing.T) {
	if len(realPublicSchemas) != 23 {
		t.Fatalf("expected 23 real public schemas, got %d", len(realPublicSchemas))
	}

	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now, SQLName: true}

	var totalTables, totalPairs, totalNotDiff int
	t.Logf("%-26s %6s %7s %8s %8s", "SCHEMA", "TABLES", "PAIRS", "DIFF", "NOT_DIFF")
	for _, sc := range realPublicSchemas {
		seen := make(map[string]struct{}, len(sc.tables))
		for _, tbl := range sc.tables {
			if _, dup := seen[tbl]; dup {
				t.Fatalf("schema %q contains duplicate table %q", sc.name, tbl)
			}
			seen[tbl] = struct{}{}
		}
		pairs := 0
		notDiff := 0
		for i := 0; i < len(sc.tables); i++ {
			for j := i + 1; j < len(sc.tables); j++ {
				a, b := sc.tables[i], sc.tables[j]
				pairs++
				v1, r1 := MatchTableNameVerdict(a, b, opts)
				v2, r2 := MatchTableNameVerdict(b, a, opts)
				if v1 != VerdictDifferent || v2 != VerdictDifferent {
					notDiff++
					t.Errorf("NOT_DIFFERENT [%s] (%q, %q) fwd=(%v,%q) rev=(%v,%q)",
						sc.name, a, b, v1, r1, v2, r2)
				}
			}
		}
		totalTables += len(sc.tables)
		totalPairs += pairs
		totalNotDiff += notDiff
		t.Logf("%-26s %6d %7d %8d %8d", sc.name, len(sc.tables), pairs, pairs-notDiff, notDiff)
	}
	t.Logf("%-26s %6d %7d %8d %8d", "TOTAL (23 schemas)", totalTables, totalPairs, totalPairs-totalNotDiff, totalNotDiff)

	// Also check schema-qualified forms (e.g. "public.<table>", "sapr3.<table>")
	// for every schema whose tables are not already schema-qualified, since
	// adding a shared "<schema>." prefix activates affix-gated rules in table_name.go.
	t.Run("schema_qualified", func(t *testing.T) {
		var qTotalTables, qTotalPairs, qTotalNotDiff int
		t.Logf("%-26s %6s %7s %8s %8s", "SCHEMA (qualified)", "TABLES", "PAIRS", "DIFF", "NOT_DIFF")
		for _, sc := range realPublicSchemas {
			if strings.Contains(sc.tables[0], ".") {
				continue // AdventureWorks is already schema-qualified
			}
			prefix := "public."
			switch sc.name {
			case "SAP-style ERP":
				prefix = "sapr3."
			case "Northwind":
				prefix = "dbo."
			}
			pairs := 0
			notDiff := 0
			for i := 0; i < len(sc.tables); i++ {
				for j := i + 1; j < len(sc.tables); j++ {
					a, b := prefix+sc.tables[i], prefix+sc.tables[j]
					pairs++
					v1, r1 := MatchTableNameVerdict(a, b, opts)
					v2, r2 := MatchTableNameVerdict(b, a, opts)
					if v1 != VerdictDifferent || v2 != VerdictDifferent {
						notDiff++
						t.Errorf("NOT_DIFFERENT [%s qualified] (%q, %q) fwd=(%v,%q) rev=(%v,%q)",
							sc.name, a, b, v1, r1, v2, r2)
					}
				}
			}
			qTotalTables += len(sc.tables)
			qTotalPairs += pairs
			qTotalNotDiff += notDiff
			t.Logf("%-26s %6d %7d %8d %8d", sc.name, len(sc.tables), pairs, pairs-notDiff, notDiff)
		}
		t.Logf("%-26s %6d %7d %8d %8d", "TOTAL (qualified)", qTotalTables, qTotalPairs, qTotalPairs-qTotalNotDiff, qTotalNotDiff)
	})
}

// TestRealPublicSchemas_PartB_AppMadeAndOnlineDDLNames verifies that genuine
// app-made dynamic table names (current day/month partitions, tmp_<uuid>,
// staging_<random>, SQL Server #temp, Hibernate HT_*, pg_temp) stay served,
// and pins how online-DDL shadow names (pt-online-schema-change _name_new,
// gh-ost _name_gho) behave against plain names on this head.
func TestRealPublicSchemas_PartB_AppMadeAndOnlineDDLNames(t *testing.T) {
	dayOpts := Options{
		RecordedAt: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
		Now:        time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC),
		SQLName:    true,
	}
	monthOpts := Options{
		RecordedAt: time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC),
		Now:        time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC),
		SQLName:    true,
	}

	type appMadeCase struct {
		category string
		rec      string
		live     string
		opts     Options
		wantDiff bool // false => must stay served (AppMinted or Unclear)
	}

	cases := []appMadeCase{
		// Current day partitions (must stay served).
		{"day_partition", "events_20261224", "events_20261225", dayOpts, false},
		{"day_partition", "events_2026_12_24", "events_2026_12_25", dayOpts, false},
		{"day_partition", "events_2026-12-24", "events_2026-12-25", dayOpts, false},
		{"day_partition", "audit_p20261224", "audit_p20261225", dayOpts, false},
		{"day_partition", "public.orders_20261224", "public.orders_20261225", dayOpts, false},

		// Current month partitions (must stay served).
		{"month_partition", "events_202611", "events_202612", monthOpts, false},
		{"month_partition", "events_2026_11", "events_2026_12", monthOpts, false},
		{"month_partition", "events_2026-11", "events_2026-12", monthOpts, false},
		{"month_partition", "ledger_p202611", "ledger_p202612", monthOpts, false},
		{"month_partition", "public.invoices_2026_11", "public.invoices_2026_12", monthOpts, false},

		// Historical static partitions (must stay refused).
		{"static_partition", "events_2020_01", "events_2020_02", monthOpts, true},
		{"static_partition", "events_20200101", "events_20200102", dayOpts, true},

		// tmp_<uuid> (hyphenated, compact hex, underscore).
		{"tmp_uuid", "tmp_550e8400-e29b-41d4-a716-446655440000", "tmp_6ba7b810-9dad-11d1-80b4-00c04fd430c8", dayOpts, false},
		{"tmp_uuid", "tmp_550e8400e29b41d4a716446655440000", "tmp_6ba7b8109dad11d180b400c04fd430c8", dayOpts, false},
		{"tmp_uuid", "tmp_550e8400_e29b_41d4_a716_446655440000", "tmp_6ba7b810_9dad_11d1_80b4_00c04fd430c8", dayOpts, false},

		// staging_<random> (hex, ULID, NanoID, 5+ digit temp id).
		{"staging_random", "staging_9f8a7b6c5d4e", "staging_1a2b3c4d5e6f", dayOpts, false},
		{"staging_random", "staging_01ARZ3NDEKTSV4RRFFQ69G5FAV", "staging_01BX5ZZKBKACTAV9WEVGEMMVRZ", dayOpts, false},
		{"staging_random", "staging_V1StGXR8_Z5jdHi6B-myT", "staging_9k2m4p7q_W3xY8zR1-abC", dayOpts, false},
		{"staging_random", "staging_104829", "staging_982341", dayOpts, false},

		// SQL Server #temp and Hibernate HT_* temp tables.
		{"hash_temp", "#temp_550e8400-e29b-41d4-a716-446655440000", "#temp_6ba7b810-9dad-11d1-80b4-00c04fd430c8", dayOpts, false},
		{"hash_temp", "#temp_9f8a7b6c5d4e", "#temp_1a2b3c4d5e6f", dayOpts, false},
		{"hash_temp", "#temp_104829", "#temp_982341", dayOpts, false},
		{"hibernate_HT", "HT_orders_550e8400-e29b-41d4-a716-446655440000", "HT_orders_6ba7b810-9dad-11d1-80b4-00c04fd430c8", dayOpts, false},
		{"hibernate_HT", "HT_orders_9f8a7b6c5d4e", "HT_orders_1a2b3c4d5e6f", dayOpts, false},
		{"hibernate_HT", "HT_104829", "HT_982341", dayOpts, false},
		{"hibernate_HT_distinct", "HT_orders", "HT_customers", dayOpts, true},

		// PostgreSQL pg_temp schema tables.
		{"pg_temp", "pg_temp_104829.work", "pg_temp_982341.work", dayOpts, false},
		{"pg_temp", "pg_temp.tmp_550e8400-e29b-41d4-a716-446655440000", "pg_temp.tmp_6ba7b810-9dad-11d1-80b4-00c04fd430c8", dayOpts, false},
		{"pg_temp_distinct", "pg_temp.orders", "pg_temp.customers", dayOpts, true},
	}

	counts := map[string][2]int{} // [served, refused]
	for _, tc := range cases {
		v, r := MatchTableNameVerdict(tc.rec, tc.live, tc.opts)
		c := counts[tc.category]
		if v == VerdictDifferent {
			c[1]++
		} else {
			c[0]++
		}
		counts[tc.category] = c
		if tc.wantDiff && v != VerdictDifferent {
			t.Errorf("[%s] (%q, %q) = (%v, %q), want VerdictDifferent", tc.category, tc.rec, tc.live, v, r)
		}
		if !tc.wantDiff && v == VerdictDifferent {
			t.Errorf("[%s] (%q, %q) = (%v, %q), want served (AppMinted/Unclear)", tc.category, tc.rec, tc.live, v, r)
		}
	}

	// Pin current-head behavior for short pg_temp_N backend IDs and
	// online-DDL shadow names (pt-online-schema-change _name_new, gh-ost
	// _name_gho) against plain names, plus self-pairs carrying a UUID.
	onlineDDLProbes := []struct {
		label    string
		rec      string
		live     string
		wantDiff bool
	}{
		{"pg_temp_short_backend_id", "pg_temp_3.work", "pg_temp_4.work", true},
		{"pt_osc_vs_plain", "_orders_new", "orders", true},
		{"pt_osc_vs_self_uuid", "_orders_550e8400-e29b-41d4-a716-446655440000_new", "_orders_6ba7b810-9dad-11d1-80b4-00c04fd430c8_new", false},
		{"ghost_vs_plain", "_orders_gho", "orders", true},
		{"ghost_vs_self_uuid", "_orders_550e8400-e29b-41d4-a716-446655440000_gho", "_orders_6ba7b810-9dad-11d1-80b4-00c04fd430c8_gho", false},
	}
	var probeLines []string
	for _, p := range onlineDDLProbes {
		v, r := MatchTableNameVerdict(p.rec, p.live, dayOpts)
		probeLines = append(probeLines, fmt.Sprintf("  PROBE %-26s (%q, %q) -> %v (%q)", p.label, p.rec, p.live, v, r))
		if p.wantDiff && v != VerdictDifferent {
			t.Errorf("[%s] (%q, %q) = (%v, %q), want VerdictDifferent", p.label, p.rec, p.live, v, r)
		}
		if !p.wantDiff && v == VerdictDifferent {
			t.Errorf("[%s] (%q, %q) = (%v, %q), want served (AppMinted/Unclear)", p.label, p.rec, p.live, v, r)
		}
	}
	t.Logf("Part B category counts (served/refused): %v\nOnline-DDL & short pg_temp current behavior:\n%s",
		counts, strings.Join(probeLines, "\n"))
}

// TestRealPublicSchemas_SchemaPrefixInvariance enforces the SCHEMA rule over
// all intra-schema pairs (all 23 schemas) and all Part B / pg_temp pairs:
// stripping equal leading schema/catalog qualifiers (unquoted, backtick-,
// double-, or bracket-quoted, single- or multi-level) yields the exact same
// verdict as judging the bare table names in both directions.
func TestRealPublicSchemas_SchemaPrefixInvariance(t *testing.T) {
	dayOpts := Options{
		RecordedAt: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
		Now:        time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC),
		SQLName:    true,
	}
	monthOpts := Options{
		RecordedAt: time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC),
		Now:        time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC),
		SQLName:    true,
	}

	type form struct {
		name string
		wrap func(name string) string
	}
	forms := []form{
		{"unquoted", func(a string) string { return "s." + a }},
		{"backtick_both", func(a string) string { return "`s`.`" + a + "`" }},
		{"backtick_schema", func(a string) string { return "`s`." + a }},
		{"dquote_both", func(a string) string { return `"` + "s" + `"."` + a + `"` }},
		{"bracket_both", func(a string) string { return "[s].[" + a + "]" }},
		{"cat_schema", func(a string) string { return "cat.s." + a }},
		{"cat_schema_backtick", func(a string) string { return "`cat`.`s`.`" + a + "`" }},
		{"cat_schema_dquote", func(a string) string { return `"cat"."s"."` + a + `"` }},
		{"cat_schema_bracket", func(a string) string { return "[cat].[s].[" + a + "]" }},
	}

	checkPair := func(t *testing.T, label, a, b string, opts Options, allForms bool) {
		t.Helper()
		baseFwd, baseFwdR := MatchTableNameVerdict(a, b, opts)
		baseRev, baseRevR := MatchTableNameVerdict(b, a, opts)
		runForms := forms
		if !allForms {
			runForms = forms[:5]
		}
		for _, f := range runForms {
			qa, qb := f.wrap(a), f.wrap(b)
			fwd, fwdR := MatchTableNameVerdict(qa, qb, opts)
			rev, revR := MatchTableNameVerdict(qb, qa, opts)
			if fwd != baseFwd {
				t.Fatalf("[%s/%s] fwd (%q, %q) = (%v, %q), want bare (%v, %q) for (%q, %q)",
					label, f.name, qa, qb, fwd, fwdR, baseFwd, baseFwdR, a, b)
			}
			if rev != baseRev {
				t.Fatalf("[%s/%s] rev (%q, %q) = (%v, %q), want bare (%v, %q) for (%q, %q)",
					label, f.name, qb, qa, rev, revR, baseRev, baseRevR, b, a)
			}
		}
	}

	// 1. ALL intra-schema pairs across all 23 real schemas (unquoted + all 4 quoted forms, both directions).
	checkedSchemaPairs := 0
	for _, sc := range realPublicSchemas {
		for i := 0; i < len(sc.tables); i++ {
			for j := i + 1; j < len(sc.tables); j++ {
				checkedSchemaPairs++
				checkPair(t, sc.name, sc.tables[i], sc.tables[j], dayOpts, false)
			}
		}
	}
	t.Logf("schema-invariance checked %d intra-schema pairs x 5 forms x 2 directions", checkedSchemaPairs)

	// 2. All 9 forms (including multi-level cat.s.*) on key real-schema, Part B, and pg_temp pairs.
	keyPairs := []struct {
		label string
		a, b  string
		opts  Options
	}{
		{"sap_T001B_TCURR", "T001B", "TCURR", dayOpts},
		{"sap_BUT000_PA0001", "BUT000", "PA0001", dayOpts},
		{"sap_DD02L_USR02", "DD02L", "USR02", dayOpts},
		{"sap_EDID4_MAKT", "EDID4", "MAKT", dayOpts},
		{"northwind_space", "Order Details", "Customers", dayOpts},
		{"kong_oauth2_keyauth", "oauth2_credentials", "keyauth_credentials", dayOpts},
		{"advworks_person", "Person.Address", "Person.AddressType", dayOpts},
		{"partB_day_part", "orders_20261224", "orders_20261225", dayOpts},
		{"partB_month_part", "invoices_2026_11", "invoices_2026_12", monthOpts},
		{"partB_static_part", "events_2020_01", "events_2020_02", monthOpts},
		{"partB_tmp_uuid", "tmp_550e8400-e29b-41d4-a716-446655440000", "tmp_6ba7b810-9dad-11d1-80b4-00c04fd430c8", dayOpts},
		{"partB_staging_hex", "staging_9f8a7b6c5d4e", "staging_1a2b3c4d5e6f", dayOpts},
		{"partB_staging_num", "staging_104829", "staging_982341", dayOpts},
		{"partB_hash_temp", "#temp_104829", "#temp_982341", dayOpts},
		{"partB_HT_num", "HT_104829", "HT_982341", dayOpts},
		{"partB_pg_temp_diff_schema_served", "pg_temp_104829.work", "pg_temp_982341.work", dayOpts},
		{"partB_pg_temp_short_diff_schema", "pg_temp_3.work", "pg_temp_4.work", dayOpts},
		{"pg_temp_same_schema_tmp_num", "tmp_104829", "tmp_982341", dayOpts},
		{"pg_temp_same_schema_short_num", "tmp_123", "tmp_456", dayOpts},
	}
	for _, kp := range keyPairs {
		checkPair(t, kp.label, kp.a, kp.b, kp.opts, true)
	}

	// Explicit pg_temp checks: same schema strips pg_temp.; different schemas stay distinct.
	if v, r := MatchTableNameVerdict("pg_temp.tmp_104829", "pg_temp.tmp_982341", dayOpts); v == VerdictDifferent {
		t.Errorf("pg_temp.tmp_104829 vs pg_temp.tmp_982341 = VerdictDifferent (%q), want served", r)
	}
	if v, r := MatchTableNameVerdict("pg_temp_3.work", "pg_temp_4.work", dayOpts); v != VerdictDifferent {
		t.Errorf("pg_temp_3.work vs pg_temp_4.work = (%v, %q), want VerdictDifferent", v, r)
	}
	if v, r := MatchTableNameVerdict("pg_temp_104829.work", "pg_temp_982341.work", dayOpts); v == VerdictDifferent {
		t.Errorf("pg_temp_104829.work vs pg_temp_982341.work = VerdictDifferent (%q), want served", r)
	}
}

// TestRealPublicSchemas_LettersRuleNoSingleLetterHeuristics verifies Fix 2:
// no jqvxyz/jqvwxz single-letter word-guessing test remains, and differing
// letter-only pieces (with trailing digits stripped) always return VerdictDifferent.
func TestRealPublicSchemas_LettersRuleNoSingleLetterHeuristics(t *testing.T) {
	opts := Options{
		RecordedAt: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
		Now:        time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC),
		SQLName:    true,
	}
	refusePairs := [][2]string{
		// Kong real-schema pair that previously tripped jqvxyz ('y' in keyauth).
		{"oauth2_credentials", "keyauth_credentials"},
		// Word+digit vs plain word containing j, q, v, x, y, z across Redis ':' prefix.
		{"user:alice1", "user:vijay"},
		{"user:dave1", "user:kevin"},
		{"user:scope1", "user:query"},
		{"user:proxy1", "user:vault"},
		{"user:zone1", "user:index"},
		{"user:oauth2", "user:keyauth"},
		// SQL table-name pieces of letters only (trailing digits stripped) -> always Different.
		{"oauth2_log", "pgsql_log"},
		{"oauth2_log", "mysql_log"},
		{"oauth2_log", "nginx_log"},
		{"scope3_data", "query_data"},
		{"AGR_PA0001", "AGR_BUT000"},
		{"OAUTH2_TOKENS", "VAULTS_TOKENS"},
		// Mixed-case TitleCase abbreviations with j/q/v/w/x/z or y-only 3-letter chunks.
		{"OrderWmsLog", "UserSrvrRow"},
		{"OrderVndrRow", "UserNtwkLog"},
		{"UserKycDocument", "OrderPymLedger"},
	}
	for _, p := range refusePairs {
		if v, r := MatchTableNameVerdict(p[0], p[1], opts); v != VerdictDifferent {
			t.Errorf("LETTERS fwd (%q, %q) = (%v, %q), want VerdictDifferent", p[0], p[1], v, r)
		}
		if v, r := MatchTableNameVerdict(p[1], p[0], opts); v != VerdictDifferent {
			t.Errorf("LETTERS rev (%q, %q) = (%v, %q), want VerdictDifferent", p[1], p[0], v, r)
		}
	}
}
