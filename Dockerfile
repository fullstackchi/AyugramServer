# Nothing is compiled here. tools/build.sh has put the static programs into bin/.
FROM busybox:1.37 AS files
COPY bin/ayugram-server-linux-* /
# The files may have lost the permission to execute, and only a folder that is
# in the image gives a new volume its owner.
RUN case "$(uname -m)" in \
		x86_64) arch=amd64 ;; \
		aarch64) arch=arm64 ;; \
		*) echo "there is no program for $(uname -m)"; exit 1 ;; \
	esac \
	&& mkdir -p /image/usr/local/bin \
	&& mkdir -m 700 /image/data \
	&& install -m 755 "/ayugram-server-linux-$arch" /image/usr/local/bin/ayugram-server

FROM scratch
COPY --from=files --chown=65532:65532 /image/ /
USER 65532:65532
ENV PATH=/usr/local/bin AYUGRAM_DATA=/data
VOLUME /data
EXPOSE 8443
ENTRYPOINT ["ayugram-server"]
