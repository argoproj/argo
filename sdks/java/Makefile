USE_NIX ?= false
GIT_TAG               := $(shell git describe --exact-match --tags --abbrev=0 2> /dev/null || echo untagged)
ifeq ($(GIT_TAG),untagged)
# "SNAPSHOT" is "latest" for Java
VERSION               := 0.0.0-SNAPSHOT
else
# remove the "v" prefix, not allowed
VERSION               := $(GIT_TAG:v=)
endif

# work dir
WD                    := $(shell echo "`pwd`/client")

DOCKER = docker run --rm --user $(shell id -u):$(shell id -g) -v $(WD):/wd --workdir /wd
# The Maven Central plugin needs Maven 3.9.2 or later.
# Secrets are passed by name (-e NAME) so their values stay out of the command line; MAVEN_GPG_KEY is multi-line.
MVN = $(DOCKER) -v $(HOME)/.m2:/tmp/.m2 \
	-e JAVA_SDK_MAVEN_PASSWORD \
	-e CENTRAL_TOKEN_USERNAME -e CENTRAL_TOKEN_PASSWORD \
	-e MAVEN_GPG_KEY -e MAVEN_GPG_PASSPHRASE \
	maven:3-eclipse-temurin-11 mvn -Duser.home=/tmp -s settings.xml
CHOWN = chown -R $(shell id -u):$(shell id -g)

# GitHub Packages first, so a Maven Central failure doesn't block the existing release path.
publish: publish-github publish-central

publish-github: generate
	# https://help.github.com/en/packages/using-github-packages-with-your-projects-ecosystem/configuring-apache-maven-for-use-with-github-packages
	# $(HOME)/.m2 must exist before docker bind mounts it, otherwise docker
	# creates it owned by root and maven cannot write to it
	mkdir -p $(HOME)/.m2
	$(MVN) deploy -DskipTests -DaltDeploymentRepository=github::default::https://maven.pkg.github.com/argoproj/argo-workflows

# Needs CENTRAL_TOKEN_USERNAME, CENTRAL_TOKEN_PASSWORD (a Central Portal user token),
# MAVEN_GPG_KEY (armoured private key) and MAVEN_GPG_PASSPHRASE.
publish-central: generate
	mkdir -p $(HOME)/.m2
	$(MVN) deploy -DskipTests -P central

generate:
ifeq ($(USE_NIX), true)
	chmod -R 777 client || exit 0
	rm -rf $(WD)
	nix build
	cp -r result/data/client ./client
	chmod -R u+w ./client
else 
	rm -Rf $(WD)
	mkdir -p $(WD)
	cp settings.xml $(WD)/settings.xml
	cat ../../api/openapi-spec/swagger.json | \
		sed 's/io.k8s.api.core.v1.//' | \
		sed 's/io.k8s.apimachinery.pkg.apis.meta.v1.//' \
		> $(WD)/swagger.json
	$(DOCKER) openapitools/openapi-generator-cli:v5.2.1 \
		generate \
		-i /wd/swagger.json \
		-g java \
		-o /wd \
		-p hideGenerationTimestamp=true \
		-p serializationLibrary=jsonb \
		-p dateLibrary=java8 \
		--api-package io.argoproj.workflow.apis \
		--invoker-package io.argoproj.workflow \
		--model-package io.argoproj.workflow.models \
		--skip-validate-spec \
		--group-id io.argoproj.workflow \
		--artifact-id argo-client-java \
		--artifact-version $(VERSION) \
		-p artifactDescription="Java client for the Argo Workflows API" \
		-p artifactUrl=https://github.com/argoproj/argo-workflows \
		-p scmUrl=https://github.com/argoproj/argo-workflows \
		-p scmConnection=scm:git:https://github.com/argoproj/argo-workflows.git \
		-p scmDeveloperConnection=scm:git:git@github.com:argoproj/argo-workflows.git \
		-p licenseName=Apache-2.0 \
		-p licenseUrl=https://www.apache.org/licenses/LICENSE-2.0.txt \
		-p developerName="Argo Workflows maintainers" \
		-p developerEmail= \
		-p developerOrganization="Argo Project" \
		-p developerOrganizationUrl=https://argoproj.github.io \
		--import-mappings Time=java.time.Instant \
		--import-mappings Affinity=io.kubernetes.client.openapi.models.V1Affinity \
		--import-mappings ConfigMapKeySelector=io.kubernetes.client.openapi.models.V1ConfigMapKeySelector \
		--import-mappings Container=io.kubernetes.client.openapi.models.V1Container \
		--import-mappings ContainerPort=io.kubernetes.client.openapi.models.V1ContainerPort \
		--import-mappings EnvFromSource=io.kubernetes.client.openapi.models.V1EnvFromSource \
		--import-mappings EnvVar=io.kubernetes.client.openapi.models.V1EnvVar \
		--import-mappings HostAlias=io.kubernetes.client.openapi.models.V1HostAlias \
		--import-mappings Lifecycle=io.kubernetes.client.openapi.models.V1Lifecycle \
		--import-mappings ListMeta=io.kubernetes.client.openapi.models.V1ListMeta \
		--import-mappings LocalObjectReference=io.kubernetes.client.openapi.models.V1LocalObjectReference \
		--import-mappings ObjectMeta=io.kubernetes.client.openapi.models.V1ObjectMeta \
		--import-mappings ObjectReference=io.kubernetes.client.openapi.models.V1ObjectReference \
		--import-mappings PersistentVolumeClaim=io.kubernetes.client.openapi.models.V1PersistentVolumeClaim \
		--import-mappings io.k8s.api.policy.v1.PodDisruptionBudgetSpec=io.kubernetes.client.openapi.models.V1PodDisruptionBudgetSpec \
		--import-mappings PodDNSConfig=io.kubernetes.client.openapi.models.V1PodDNSConfig \
		--import-mappings PodSecurityContext=io.kubernetes.client.openapi.models.V1PodSecurityContext \
		--import-mappings Probe=io.kubernetes.client.openapi.models.V1Probe \
		--import-mappings ResourceRequirements=io.kubernetes.client.openapi.models.V1ResourceRequirements \
		--import-mappings SecretKeySelector=io.kubernetes.client.openapi.models.V1SecretKeySelector \
		--import-mappings SecurityContext=io.kubernetes.client.openapi.models.V1SecurityContext \
		--import-mappings Toleration=io.kubernetes.client.openapi.models.V1Toleration \
		--import-mappings Volume=io.kubernetes.client.openapi.models.V1Volume \
		--import-mappings VolumeDevice=io.kubernetes.client.openapi.models.V1VolumeDevice \
		--import-mappings VolumeMount=io.kubernetes.client.openapi.models.V1VolumeMount \
		--generate-alias-as-model
	# https://vsupalov.com/docker-shared-permissions/#set-the-docker-user-when-running-your-container
	$(CHOWN) $(WD) || sudo $(CHOWN) $(WD)
	# adding kubernetes-client, the Java 11 target and the Maven Central profile
	cd client && sed 's/<dependencies>/<dependencies><dependency><groupId>io.kubernetes<\/groupId><artifactId>client-java<\/artifactId><version>28.0.0<\/version><\/dependency>/g' pom.xml | sed 's/<java.version>1.8<\/java.version>/<java.version>11<\/java.version>/' | sed '/<email><\/email>/d' | sed '/<profiles>/r ../central-profile.xml' > tmp && mv tmp pom.xml
endif

client/pom.xml: generate

# -P central checks the Maven Central profile builds; it only signs and uploads on deploy.
install: client/pom.xml
	mvn -f client -P central -Dgpg.skip install

test:
	../../hack/access-token.sh init
	kubectl delete wf --all
	env ARGO_TOKEN="`../../hack/access-token.sh get`" mvn -f tests test
