// Copyright 2024 The Kubetail Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

use std::fs;
use std::path::PathBuf;

use jiff::Timestamp;
use tokio::sync::mpsc::{self};
use tokio::sync::oneshot;
use tokio_stream::wrappers::ReceiverStream;
use tokio_util::sync::CancellationToken;
use tokio_util::task::TaskTracker;
use types::cluster_agent::log_records_service_server::LogRecordsService;
use types::cluster_agent::{LogRecord, LogRecordsStreamRequest};

use rgkl::{stream_backward, stream_forward};

use tonic::{Request, Response, Status};

use crate::authorizer::Authorizer;

#[derive(Debug)]
pub struct LogRecordsImpl {
    ctx: CancellationToken,
    task_tracker: TaskTracker,
    logs_dir: PathBuf,
    authorizer: Authorizer,
}

impl LogRecordsImpl {
    pub fn new(
        ctx: CancellationToken,
        task_tracker: TaskTracker,
        logs_dir: PathBuf,
        authorizer: Authorizer,
    ) -> Self {
        Self {
            ctx,
            task_tracker,
            logs_dir,
            authorizer,
        }
    }

    fn get_log_filename(&self, request: &LogRecordsStreamRequest) -> Result<PathBuf, Status> {
        let container_id = match request.container_id.split_once("://") {
            Some((_, second)) => second,
            None => &request.container_id,
        };

        let path = self.logs_dir.join(format!(
            "{}_{}_{}-{}.log",
            request.pod_name, request.namespace, request.container_name, container_id
        ));

        fs::canonicalize(&path).map_err(|e| {
            Status::new(
                tonic::Code::NotFound,
                format!(
                    "failed to access log file {}: {}",
                    path.to_string_lossy(),
                    e
                ),
            )
        })
    }
}

#[tonic::async_trait]
impl LogRecordsService for LogRecordsImpl {
    type StreamForwardStream = ReceiverStream<Result<LogRecord, Status>>;
    type StreamBackwardStream = ReceiverStream<Result<LogRecord, Status>>;

    #[tracing::instrument]
    async fn stream_backward(
        &self,
        request: Request<LogRecordsStreamRequest>,
    ) -> Result<Response<Self::StreamBackwardStream>, Status> {
        let identity = crate::auth::identity_from(&request)?;
        let request = request.into_inner();
        let namespaces = vec![request.namespace.clone()];
        self.authorizer
            .is_authorized(&identity, &namespaces, "get")
            .await?;

        let file_path = self.get_log_filename(&request)?;
        let (tx, rx) = mpsc::channel(100);
        let local_ctx = self.ctx.child_token();

        self.task_tracker.spawn(async move {
            stream_backward::stream_backward(
                local_ctx,
                &file_path,
                request.start_time.parse::<Timestamp>().ok(),
                request.stop_time.parse::<Timestamp>().ok(),
                if request.grep.is_empty() {
                    None
                } else {
                    Some(&request.grep)
                },
                tx,
            )
            .await;
        });

        Ok(Response::new(ReceiverStream::new(rx)))
    }

    #[tracing::instrument]
    async fn stream_forward(
        &self,
        request: Request<LogRecordsStreamRequest>,
    ) -> Result<Response<Self::StreamForwardStream>, Status> {
        let identity = crate::auth::identity_from(&request)?;
        let request = request.into_inner();
        let namespaces = vec![request.namespace.clone()];
        self.authorizer
            .is_authorized(&identity, &namespaces, "get")
            .await?;

        let file_path = self.get_log_filename(&request)?;

        let (tx, rx) = mpsc::channel(100);
        let (opened_tx, opened_rx) = oneshot::channel();
        let local_ctx = self.ctx.child_token();

        self.task_tracker.spawn(async move {
            stream_forward::stream_forward(
                local_ctx,
                &file_path,
                request.start_time.parse::<Timestamp>().ok(),
                request.stop_time.parse::<Timestamp>().ok(),
                if request.grep.is_empty() {
                    None
                } else {
                    Some(&request.grep)
                },
                request.tail_lines,
                request.follow_from(),
                tx,
                opened_tx,
            )
            .await;
        });

        // The response tells the client that a follow misses no line from now on.
        // An error means that the file failed to open, which the stream reports.
        let _ = opened_rx.await;

        Ok(Response::new(ReceiverStream::new(rx)))
    }
}

#[cfg(test)]
mod tests {
    #![allow(clippy::unwrap_used)]

    use super::*;
    use crate::auth::Identity;
    use crate::authorizer::{AccessReviewer, Authorizer};
    use k8s_openapi::api::authorization::v1::SubjectAccessReview;
    use std::collections::{BTreeMap, BTreeSet};
    use std::fs::File;
    use std::io::Write;
    use std::path::PathBuf;
    use std::sync::Arc;
    use std::time::Duration;
    use tokio::time;
    use tokio_stream::StreamExt;
    use tokio_util::sync::CancellationToken;
    use tokio_util::task::TaskTracker;
    use types::cluster_agent::FollowFrom;
    use types::cluster_agent::log_records_service_server::LogRecordsService;

    #[derive(Debug)]
    struct DenyReviewer;

    #[tonic::async_trait]
    impl AccessReviewer for DenyReviewer {
        async fn review(&self, _sar: SubjectAccessReview) -> Result<bool, Status> {
            Ok(false)
        }
    }

    fn denied_authorizer() -> Authorizer {
        Authorizer::with_reviewer(Arc::new(DenyReviewer))
    }

    fn req_with_identity(payload: LogRecordsStreamRequest) -> Request<LogRecordsStreamRequest> {
        let mut req = Request::new(payload);
        req.extensions_mut().insert(Arc::new(Identity {
            user: "restricted-user".to_owned(),
            groups: BTreeSet::new(),
            extras: BTreeMap::new(),
        }));
        req
    }

    fn missing_log_request() -> LogRecordsStreamRequest {
        LogRecordsStreamRequest {
            namespace: "restricted-ns".to_owned(),
            pod_name: "missing-pod".to_owned(),
            container_name: "app".to_owned(),
            container_id: "container-id".to_owned(),
            ..LogRecordsStreamRequest::default()
        }
    }

    fn service(authorizer: Authorizer) -> LogRecordsImpl {
        LogRecordsImpl::new(
            CancellationToken::new(),
            TaskTracker::new(),
            PathBuf::from("/definitely/missing/kubetail-test-logs"),
            authorizer,
        )
    }

    #[tokio::test]
    async fn stream_forward_denies_before_file_lookup() {
        let svc = service(denied_authorizer());

        let status = svc
            .stream_forward(req_with_identity(missing_log_request()))
            .await
            .unwrap_err();

        assert_eq!(status.code(), tonic::Code::PermissionDenied);
    }

    #[tokio::test]
    async fn stream_backward_denies_before_file_lookup() {
        let svc = service(denied_authorizer());

        let status = svc
            .stream_backward(req_with_identity(missing_log_request()))
            .await
            .unwrap_err();

        assert_eq!(status.code(), tonic::Code::PermissionDenied);
    }

    #[derive(Debug)]
    struct AllowReviewer;

    #[tonic::async_trait]
    impl AccessReviewer for AllowReviewer {
        async fn review(&self, _sar: SubjectAccessReview) -> Result<bool, Status> {
            Ok(true)
        }
    }

    // The client reads the past log once the follow has responded, so a line
    // written after the response must be in the follow
    #[tokio::test(flavor = "multi_thread")]
    async fn stream_forward_responds_once_the_file_is_open() {
        let logs_dir = tempfile::tempdir().unwrap();
        let log_path = logs_dir.path().join("pod_ns_app-id.log");
        let mut log_file = File::create(&log_path).unwrap();
        writeln!(log_file, "2024-10-01T05:40:46Z stdout F before").unwrap();

        let ctx = CancellationToken::new();
        let svc = LogRecordsImpl::new(
            ctx.clone(),
            TaskTracker::new(),
            logs_dir.path().to_path_buf(),
            Authorizer::with_reviewer(Arc::new(AllowReviewer)),
        );
        let response = svc
            .stream_forward(req_with_identity(LogRecordsStreamRequest {
                namespace: "ns".to_owned(),
                pod_name: "pod".to_owned(),
                container_name: "app".to_owned(),
                container_id: "containerd://id".to_owned(),
                follow_from: FollowFrom::End.into(),
                ..LogRecordsStreamRequest::default()
            }))
            .await
            .unwrap();
        writeln!(log_file, "2024-10-01T05:40:47Z stdout F after").unwrap();

        let record = time::timeout(Duration::from_secs(10), response.into_inner().next())
            .await
            .expect("timed out waiting for the line")
            .unwrap();
        assert_eq!(record.unwrap().message, "after");
        ctx.cancel();
    }
}
