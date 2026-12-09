"""Guest package preparation shared by the disposable VM harness."""

# Ubuntu mirrors briefly serve indexes that do not match their Release file
# while they sync ("Mirror sync in progress?"). Retry the index update with
# backoff instead of failing a whole disposable run on a transient mirror. The
# whole update-and-install sequence retries, since an update can succeed while
# leaving a source out of the index.
GUEST_APT_PREPARE = ('for attempt in 1 2 3 4 5 6; do apt-get -o Acquire::Retries=3 update -qq && apt-get -o Acquire::Retries=3 install -y -qq python3-apt sudo && break; [ $attempt = 6 ] && exit 1; sleep 20; done')
